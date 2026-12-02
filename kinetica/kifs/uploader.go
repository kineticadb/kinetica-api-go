package kifs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
	"go.uber.org/zap"
)

// FileUploader uploads local files to KiFS.
//
// It is what FileHandler's uploads use once they have checked their
// arguments; it does not check that the remote directory exists or that
// names were given. It resolves the names to local files as the handler
// does, and refuses what the handler refuses there.
// It holds no state between calls but its options, so one FileUploader can
// be used by several goroutines at once, as long as its options are not
// changed while an upload runs.
type FileUploader struct {
	db      *kinetica.Kinetica
	options *FileHandlerOptions
}

// NewFileUploader creates a FileUploader with options, or new default
// options if nil. As FileHandler does, it keeps the options object itself:
// a change made to it afterwards applies to the uploads started after the
// change.
func NewFileUploader(db *kinetica.Kinetica, options *FileHandlerOptions) *FileUploader {
	if options == nil {
		options = NewDefaultFileHandlerOptions()
	}
	return &FileUploader{db: db, options: options}
}

// Upload uploads the files fileNames names, which may be glob patterns, into
// the KiFS directory remoteDirName.
//
// The names are resolved to local files first (see
// FileHandler.UploadFilesWithOptions).
// Then the files larger than the split size are uploaded in parts, one file
// at a time, and the others in batches of up to the split size, several
// batches at a time. A failure does not stop the rest: there is a result for
// each multi-part file, each batch and each file that could not be read, and
// the failures are returned together as one kinetica.KindAPI error, a line
// each, along with every result.
//
// Nothing is uploaded, and the call fails with a kinetica.KindConfig error,
// if a name cannot be resolved (a file that does not exist, a pattern that
// matches no file, a directory holding none, a directory that cannot be
// read), or if two different local files would go to the same KiFS path.
func (u *FileUploader) Upload(ctx context.Context, fileNames []string, remoteDirName string,
	uploadOptions *UploadOptions, listener FileUploadListener) ([]*Result, error) {
	options := currentOptions(u.options)
	if err := options.Validate(); err != nil {
		return nil, err
	}
	job := newUploadJob(u.db, options, remoteDirName, uploadOptions, listener)
	locals, remotes, err := job.resolve(fileNames)
	if err != nil {
		return nil, err
	}
	return job.uploadResolved(ctx, locals, remotes)
}

// uploadJob is one upload: its settings, and the listener told of it.
type uploadJob struct {
	db            *kinetica.Kinetica
	log           *zap.Logger
	options       FileHandlerOptions
	uploadOptions UploadOptions
	remoteDirName string
	listener      FileUploadListener
}

func newUploadJob(db *kinetica.Kinetica, options FileHandlerOptions, remoteDirName string,
	uploadOptions *UploadOptions, listener FileUploadListener) *uploadJob {
	if uploadOptions == nil {
		uploadOptions = NewDefaultUploadOptions()
	}
	if listener == nil {
		listener = &NoOpUploadListener{}
	}
	return &uploadJob{
		db:            db,
		log:           loggerOf(db),
		options:       options,
		uploadOptions: *uploadOptions,
		remoteDirName: remoteDirName,
		listener:      listener,
	}
}

// resolve resolves the names to upload into the local files found and the
// KiFS name of each, in the order found. See resolveFiles.
func (j *uploadJob) resolve(fileNames []string) (locals, remotes []string, err error) {
	return resolveFiles(j.log, fileNames, j.remoteDirName, j.uploadOptions.Recursive)
}

// uploadResolved uploads the files resolved, each to its KiFS name: the
// multi-part files first, then the full-file batches.
func (j *uploadJob) uploadResolved(ctx context.Context, locals, remotes []string) ([]*Result, error) {
	manager, multiPart := categorizeFilesBySize(j.log, locals, remotes, j.options.FileSizeToSplit)

	j.log.Debug(fmt.Sprintf("Found %d full-file batches and %d multi-part files to upload",
		len(manager.batches), len(multiPart)))

	results := j.uploadMultiPartFiles(ctx, multiPart)
	results = append(results, j.uploadFullFiles(ctx, manager.batches)...)

	// Reached only with no names given, or when every file resolved has
	// gone since: a name that resolves to nothing is refused before this.
	if len(manager.batches) == 0 && len(multiPart) == 0 {
		j.log.Warn("No files found to upload ...")
	}

	// Report every failure together, rather than the first one only.
	if err := aggregateFailures(results); err != nil {
		return results, err
	}
	return results, nil
}

// uploadMultiPartFiles uploads the multi-part files one at a time. Each gets
// a result named by its local path.
func (j *uploadJob) uploadMultiPartFiles(ctx context.Context, files []localRemote) []*Result {
	results := make([]*Result, 0, len(files))
	for _, f := range files {
		result := &Result{FileName: f.local, IsMultiPart: true, OpMode: OpModeUpload}
		size, err := j.uploadMultiPartFile(ctx, f.local, f.remote)
		if err == nil {
			// Success is logged at DEBUG only
			j.log.Debug(fmt.Sprintf("Uploaded multi-part file: %s -> %s", f.local, f.remote))
			result.Successful = true
			result.BytesTransferred = size
		} else {
			message := fmt.Sprintf("Failed to upload multi-part file <%s>: %s", f.local, err.Error())
			j.log.Error(message)
			result.Error = &messageError{message: message, cause: errors.Unwrap(err)}
			result.ErrorMessage = message
		}
		results = append(results, result)
	}
	return results
}

// batchOutcome is the outcome of one full-file batch request.
type batchOutcome struct {
	names []string
	bytes int64
	err   error
}

// uploadFullFiles uploads the full-file batches, several at a time.
//
// Each batch is read and its request started at once. The requests started
// are waited for once as many batches as the thread pool size have been
// started, or once the payload
// bytes they hold reach MaxUploadBytesInFlight, whichever comes first; the
// byte ceiling is what bounds memory, since every payload stays resident
// until its request has finished.
//
// As each request finishes, its batch's result goes to the listener, from
// this goroutine, in the order they finish. A cancelled ctx fails the
// requests still running, which are reported as failed batches.
func (j *uploadJob) uploadFullFiles(ctx context.Context, batches []fileBatch) []*Result {
	poolSize := max(j.options.ThreadPoolSize, 1)
	maxBytesInFlight := j.options.MaxUploadBytesInFlight

	var results []*Result
	// At most poolSize requests are outstanding at once, so no sender blocks.
	outcomes := make(chan batchOutcome, poolSize)
	outstanding := 0
	count := 0
	var bytesInFlight int64

	for _, batch := range batches {
		names, data, bytes := j.readFullFileBatch(batch, &results)

		bytesInFlight += bytes
		// Every file in the batch was unreadable, so there is nothing to
		// send. The batch still counts toward the wave.
		if len(names) > 0 {
			request := &kinetica.UploadFilesRequest{FileNames: names, FileData: data, Options: j.ttlOptions()}
			outstanding++
			go func() {
				outcomes <- batchOutcome{names: names, bytes: bytes, err: j.uploadFiles(ctx, request)}
			}()
		}
		count++

		if ceiling := waveCeiling(count, poolSize, bytesInFlight, maxBytesInFlight); ceiling != "" {
			j.log.Debug(fmt.Sprintf(
				"Upload full-file batches: %s ceiling reached (%d batches, %d bytes in flight)",
				ceiling, count, bytesInFlight))
			results = j.collectFullFileBatches(outcomes, outstanding, results)
			outstanding = 0
			count = 0
			bytesInFlight = 0
		}
	}

	return j.collectFullFileBatches(outcomes, outstanding, results)
}

// readFullFileBatch reads the files of one full-file batch, returning the
// KiFS names and contents of those read and their total size.
//
// A file that cannot be read gets a failed result, reported to the
// listener's OnFullFileUpload at once, and the rest of the batch is still
// uploaded.
func (j *uploadJob) readFullFileBatch(batch fileBatch, results *[]*Result) (names []string, data [][]byte, bytes int64) {
	for _, f := range batch.files {
		contents, err := os.ReadFile(f.local)
		if err != nil {
			message := fmt.Sprintf("Failed to read source file <%s>: %s", f.local, ioFailureMessage(f.local, err))
			j.log.Error(message)

			result := failureResult(f.local, OpModeUpload, message, err)
			j.listener.OnFullFileUpload(result)
			*results = append(*results, result)
			continue
		}
		bytes += int64(len(contents))
		names = append(names, f.remote)
		data = append(data, contents)
	}
	return names, data, bytes
}

// collectFullFileBatches waits for the outstanding full-file batch requests,
// reporting each as it finishes, and returns results with theirs added.
//
// A batch gets a result listing its files, whether its request succeeded or
// failed: the one request fails for every file in it, and the files could
// not otherwise be told from those of the batches that went up. A failed
// batch's message names them too, ahead of the request's error.
func (j *uploadJob) collectFullFileBatches(outcomes <-chan batchOutcome, outstanding int, results []*Result) []*Result {
	for ; outstanding > 0; outstanding-- {
		outcome := <-outcomes
		var result *Result
		if outcome.err == nil {
			// Success is logged at DEBUG only
			j.log.Debug(fmt.Sprintf("Uploaded batch of %d files", len(outcome.names)))
			result = &Result{
				FullFileNames:    outcome.names,
				Successful:       true,
				OpMode:           OpModeUpload,
				BytesTransferred: outcome.bytes,
			}
		} else {
			message := fmt.Sprintf("Failed to upload [%s]: %s",
				strings.Join(outcome.names, ", "), kinetica.ErrorMessage(outcome.err))
			j.log.Error("Error in full file upload batch: " + message)
			result = failureResult("", OpModeUpload, message, outcome.err)
			result.FullFileNames = outcome.names
		}
		j.listener.OnFullFileUpload(result)
		results = append(results, result)
	}
	return results
}

// multiPartJob is a multi-part upload job: its ID and the file it writes.
type multiPartJob struct {
	id     string
	remote string
}

// uploadMultiPartFile uploads a large file in parts. It returns the number of
// bytes uploaded, or, on failure, a *messageError with the failure's message.
//
// The job is initiated first. Then the file is opened and its parts are
// read and uploaded in turn, and the job is completed. If anything after
// the initiation fails before the completion is sent (opening or reading the
// file, or uploading a part) a cancel is sent for the job. A failed
// initiation is not cancelled, since there is no job yet, and a failed
// completion is not cancelled either, which leaves the server to discard the
// uncommitted job on its own. A failed cancel is logged and the original
// error returned.
//
// If ctx is cancelled, the cancel is still sent, without ctx's cancellation,
// so that the server can discard the job; its failure is logged.
//
// The listener hears of each part uploaded, and of the job's completion or
// cancellation with the results of every stage so far.
func (j *uploadJob) uploadMultiPartFile(ctx context.Context, local, remote string) (int64, error) {
	job := multiPartJob{id: uuid.NewString(), remote: remote}
	var stages []*Result

	if err := j.sendStage(ctx, job, MultiPartOpInit, 0, 0, nil, &stages); err != nil {
		return 0, err
	}

	completing := false
	size, err := j.uploadPartsAndComplete(ctx, job, local, &stages, &completing)

	if !completing {
		if cancelErr := j.sendStage(detachedIfDone(ctx), job, MultiPartOpCancel, 0, 0, nil, &stages); cancelErr != nil {
			// Logged, not returned: the error that caused the cancel is the
			// one the caller needs.
			j.log.Error("Failed to cancel upload job: " + cancelErr.Error())
		}
	}
	return size, err
}

// uploadPartsAndComplete opens the file, uploads its parts and completes the
// job, setting completing once the completion is about to be sent.
func (j *uploadJob) uploadPartsAndComplete(ctx context.Context, job multiPartJob, local string,
	stages *[]*Result, completing *bool) (int64, error) {
	// A failure to open or read the file gets a message that leaves out its
	// cause, which the error wraps
	ioFailure := func(err error) error {
		return &messageError{
			message: fmt.Sprintf("Error uploading multi-part file <%s> to <%s>", local, job.remote),
			cause:   err,
		}
	}

	file, err := os.Open(local)
	if err != nil {
		return 0, ioFailure(err)
	}
	defer file.Close()
	info, err := os.Stat(local)
	if err != nil {
		return 0, ioFailure(err)
	}
	fileSize := info.Size()
	// At least 1, as the options only accept a positive size; max keeps the
	// division safe regardless.
	partSize := max(j.options.FileSizeToSplit, 1)
	// The number of parts actually sent, rounded up, so a size that is an
	// exact multiple of the part size gets no empty last part.
	numParts := (fileSize + partSize - 1) / partSize

	j.log.Debug(fmt.Sprintf("Starting multi-part upload: %s -> %s (%d parts)", local, job.remote, numParts))

	for partNum := int64(0); partNum < numParts; partNum++ {
		offset := partNum * partSize
		buffer := make([]byte, min(fileSize-offset, partSize))

		// io.ReadFull fails on a short read, rather than a short part being
		// sent.
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return 0, ioFailure(err)
		}
		if _, err := io.ReadFull(file, buffer); err != nil {
			return 0, ioFailure(err)
		}

		if err := j.sendStage(ctx, job, MultiPartOpUploadPart, partNum+1, numParts, buffer, stages); err != nil {
			return 0, err
		}
	}

	*completing = true
	if err := j.sendStage(ctx, job, MultiPartOpComplete, 0, 0, nil, stages); err != nil {
		return 0, err
	}
	return fileSize, nil
}

// ttlOptions returns the ttl option, if a TTL is set.
func (j *uploadJob) ttlOptions() map[string]string {
	options := make(map[string]string)
	if j.uploadOptions.TTL > 0 {
		options["ttl"] = strconv.FormatInt(j.uploadOptions.TTL, 10)
	}
	return options
}

// sendStage sends one stage of a multi-part upload, records its result and
// tells the listener.
//
// A data part carries its part number; the data-less stages (init, complete,
// cancel) carry the ttl option when one is set. On failure, the server's
// error is logged and a *messageError naming the stage and the file
// returned.
func (j *uploadJob) sendStage(ctx context.Context, job multiPartJob, operation MultiPartOperation,
	partNumber, totalParts int64, data []byte, stages *[]*Result) error {
	options := map[string]string{
		"multipart_operation":   operation.String(),
		"multipart_upload_uuid": job.id,
	}
	fileData := [][]byte{}
	if operation == MultiPartOpUploadPart {
		options["multipart_upload_part_number"] = strconv.FormatInt(partNumber, 10)
		fileData = [][]byte{data}
	} else {
		for key, value := range j.ttlOptions() {
			options[key] = value
		}
	}
	request := &kinetica.UploadFilesRequest{FileNames: []string{job.remote}, FileData: fileData, Options: options}

	if err := j.uploadFiles(ctx, request); err != nil {
		j.log.Error(kinetica.ErrorMessage(err))
		message := fmt.Sprintf("Could not complete upload stage <%s> for file <%s>", operation, job.remote)
		j.log.Error(message)
		return &messageError{message: message, cause: err}
	}

	uploadInfo := &MultiPartUploadInfo{
		UUID:             job.id,
		FileName:         job.remote,
		PartOperation:    operation,
		UploadPartNumber: partNumber,
		TotalParts:       totalParts,
	}
	result := NewMultiPartUploadResult(job.remote, uploadInfo, true, nil)
	result.BytesTransferred = int64(len(data))
	// Only the completing stage names the uploaded file.
	if operation == MultiPartOpComplete {
		result.FullFileNames = []string{job.remote}
	}
	*stages = append(*stages, result)

	// The initiating stage is recorded but not reported.
	switch operation {
	case MultiPartOpUploadPart:
		j.listener.OnPartUpload(result)
	case MultiPartOpCancel:
		if listener, ok := j.listener.(MultiPartUploadCancelListener); ok {
			listener.OnMultiPartUploadCancel(append([]*Result(nil), *stages...))
		}
	case MultiPartOpComplete:
		j.listener.OnMultiPartUploadComplete(append([]*Result(nil), *stages...))
	}
	return nil
}

// uploadFiles sends an /upload/files request, failing at once, without
// sending it, if ctx has ended.
func (j *uploadJob) uploadFiles(ctx context.Context, request *kinetica.UploadFilesRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := j.db.UploadFiles(ctx, request)
	return err
}

// waveCeiling decides whether a wave of full-file batches is ready to wait
// for, naming the ceiling reached: "thread" once it holds poolSize batches,
// "byte" once its payloads reach maxBytesInFlight (reported in preference),
// "" otherwise.
func waveCeiling(count, poolSize int, bytesInFlight, maxBytesInFlight int64) string {
	threadCeiling := count%max(poolSize, 1) == 0
	byteCeiling := bytesInFlight >= maxBytesInFlight

	switch {
	case byteCeiling:
		return "byte"
	case threadCeiling:
		return "thread"
	default:
		return ""
	}
}

// resolveFiles resolves the names to upload, which may be glob patterns,
// to local files and the KiFS name of each under remoteDirName.
//
// A name that exists is taken as it is written, whatever characters it
// holds: q[1].csv is the file of that name when there is one, and a pattern
// only when there is not. Otherwise:
//
//   - A glob pattern is searched for (see searchLocalDirectories), below
//     its directory's own level only when recursive is set.
//   - A directory given by name uploads its files as <directory>/* does,
//     those below it too when recursive is set, each to its path below the
//     directory.
//   - A file given by name is uploaded alone, from its directory and file
//     name joined (./<name> for a bare name, which its result and messages
//     then show), to <remote dir>/<file name>. Recursion applies to patterns
//     and directories only: a file given by name never uploads same-named
//     files below its directory.
//
// Every name is resolved before anything is refused. Then, in this order:
//
//   - If any name could not be resolved (a file that does not exist, a
//     pattern that matches no file, a directory holding none, or a
//     directory that cannot be read), the resolution fails with one
//     kinetica.KindConfig error naming each such name and what is wrong with
//     it, caused by the errors reading the directories, if any.
//   - If two different local files would be uploaded to the same KiFS path,
//     it fails with a kinetica.KindConfig error naming the path and the
//     files. The same local file resolved twice for one KiFS path, however
//     its path is written, is kept once.
//
// An invalid pattern fails the resolution at once, with the error
// searchLocalDirectories gives.
func resolveFiles(log *zap.Logger, fileNames []string, remoteDirName string, recursive bool) (locals, remotes []string, err error) {
	locals, remotes, problems, err := findLocalFiles(log, fileNames, remoteDirName, recursive)
	if err != nil {
		return nil, nil, err
	}
	if len(problems) > 0 {
		return nil, nil, resolutionError(problems)
	}
	return uniqueUploads(locals, remotes)
}

// resolutionProblem is a name given to upload that could not be resolved to
// local files.
type resolutionProblem struct {
	// name is the name as it was given.
	name string
	// reason is what is wrong with it.
	reason string
	// cause is the error reading the local file system, if that is what is
	// wrong; nil for a name that simply resolves to no file.
	cause error
}

// resolutionError is the one error for every name that could not be
// resolved: a first line, then a line for each name and its reason, in the
// order given. Its cause joins the problems' causes.
func resolutionError(problems []resolutionProblem) error {
	var message strings.Builder
	message.WriteString("Local files could not be resolved; nothing was uploaded:")
	var causes []error
	for _, problem := range problems {
		message.WriteString("\n  " + problem.name + ": " + problem.reason)
		if problem.cause != nil {
			causes = append(causes, problem.cause)
		}
	}
	return &kinetica.Error{Kind: kinetica.KindConfig, Msg: message.String(), Cause: errors.Join(causes...)}
}

// findLocalFiles resolves each name to upload to the local files it names
// and the KiFS name of each, as resolveFiles describes, in the order found.
// A name that cannot be resolved is returned as a problem and the names
// after it are still resolved; only an invalid pattern is an error.
func findLocalFiles(log *zap.Logger, fileNames []string, remoteDirName string, recursive bool) (
	locals, remotes []string, problems []resolutionProblem, err error) {
	// search adds the files a pattern finds under a directory, or the
	// problem that it found none or could not look.
	search := func(fileName, baseDir, pattern, noneFound string) error {
		foundLocals, foundRemotes, err := searchLocalDirectories(log, baseDir, pattern, remoteDirName, recursive)
		var syntax *GlobSyntaxError
		switch {
		case errors.As(err, &syntax):
			return err
		case err != nil:
			problems = append(problems, resolutionProblem{name: fileName, reason: kinetica.ErrorMessage(err), cause: err})
		case len(foundLocals) == 0:
			problems = append(problems, resolutionProblem{name: fileName, reason: noneFound})
		default:
			locals = append(locals, foundLocals...)
			remotes = append(remotes, foundRemotes...)
		}
		return nil
	}

	for _, fileName := range fileNames {
		baseDir, pattern := parseFileName(fileName)
		// The directory and the name are joined as they are, so a bare name
		// is ./<name>.
		fullPath := baseDir + string(filepath.Separator) + pattern

		// Only a pattern or a directory is searched for: a file given by
		// name never uploads same-named files below its directory.
		switch {
		case isGlobPattern(pattern) && !localPathExists(fullPath):
			// A pattern only because nothing has that very name
			if err := search(fileName, baseDir, pattern, "no local file matches the pattern"); err != nil {
				return nil, nil, nil, err
			}
		case localDirExists(fileName):
			// Its files, as <directory>/* gives them
			if err := search(fileName, fileName, "*", "the directory holds no file to upload"); err != nil {
				return nil, nil, nil, err
			}
		case pattern != "" && localPathExists(fullPath):
			// A file. Its KiFS name keeps any directories the name has from
			// the first one with a glob character on.
			locals = append(locals, fullPath)
			remotes = append(remotes, remoteDirName+KifsPathSeparator+filepath.ToSlash(pattern))
		default:
			problems = append(problems, resolutionProblem{name: fileName, reason: "no such local file"})
		}
	}
	return locals, remotes, problems, nil
}

// uniqueUploads returns the files resolved with each upload kept once: a
// local file resolved again for the same KiFS path, however its path is
// written, is dropped. Two different local files resolved for one KiFS path
// would overwrite each other, and fail with a kinetica.KindConfig error
// naming each such path and its files.
func uniqueUploads(locals, remotes []string) (uniqueLocals, uniqueRemotes []string, err error) {
	// The different local files resolved for each KiFS path, and the paths
	// with more than one, in the order found
	sources := make(map[string][]string, len(remotes))
	var contested []string

	for i, local := range locals {
		remote := remotes[i]
		known, seen := sources[remote]
		switch {
		case !seen:
			uniqueLocals = append(uniqueLocals, local)
			uniqueRemotes = append(uniqueRemotes, remote)
		case slices.ContainsFunc(known, func(other string) bool { return sameLocalFile(other, local) }):
			continue
		case len(known) == 1:
			contested = append(contested, remote)
		}
		sources[remote] = append(known, local)
	}

	if len(contested) == 0 {
		return uniqueLocals, uniqueRemotes, nil
	}
	var message strings.Builder
	message.WriteString("Different local files would be uploaded to the same KiFS path; nothing was uploaded:")
	for _, remote := range contested {
		message.WriteString("\n  " + remote + ": " + strings.Join(sources[remote], ", "))
	}
	return nil, nil, kinetica.NewError(kinetica.KindConfig, message.String())
}

// sameLocalFile reports whether two local paths name the same file, however
// each is written: compared absolute and cleaned, without following links.
func sameLocalFile(one, other string) bool {
	absolute := func(path string) string {
		if resolved, err := normalizeAbsolute(path); err == nil {
			path = resolved
		}
		return filepath.Clean(path)
	}
	return absolute(one) == absolute(other)
}
