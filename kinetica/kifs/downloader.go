package kifs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
	"go.uber.org/zap"
)

// FileDownloader downloads files from KiFS into a local directory.
//
// It is what FileHandler's downloads use once they have checked their
// arguments; it makes none of those checks itself (the names given being
// non-empty and the local directory existing). It holds no state between
// calls but its options, so one FileDownloader can be used by several
// goroutines at once, as long as its options are not changed while a
// download runs.
type FileDownloader struct {
	db      *kinetica.Kinetica
	options *FileHandlerOptions
}

// NewFileDownloader creates a FileDownloader with options, or new default
// options if nil. As FileHandler does, it keeps the options object itself:
// a change made to it afterwards applies to the downloads started after the
// change.
func NewFileDownloader(db *kinetica.Kinetica, options *FileHandlerOptions) *FileDownloader {
	if options == nil {
		options = NewDefaultFileHandlerOptions()
	}
	return &FileDownloader{db: db, options: options}
}

// Download downloads the KiFS files fileNames names (files, directories or
// KiFS wildcards) into the existing local directory localDirName.
//
// Each name is looked up with /show/files first; a failed lookup fails the
// download before anything is fetched. The files larger than the split size
// are then downloaded in parts, one file at a time, and the others in
// batches of up to the split size, one batch at a time. Each file is saved
// at its path below the KiFS path it was asked for by, under localDirName
// (see downloadRelativePath), its subdirectories made as needed; a file
// named twice is downloaded once. Unless downloadOptions overwrite, a file
// that exists locally is not fetched and gets no result (see
// DownloadOptions.OverwriteExisting). A failure does not stop the rest:
// there is a result for each file fetched or refused, named by its KiFS
// path, and the failures are returned together as one kinetica.KindAPI
// error, a line each, along with every result.
func (d *FileDownloader) Download(ctx context.Context, fileNames []string, localDirName string,
	downloadOptions *DownloadOptions, listener FileDownloadListener) ([]*Result, error) {
	return d.download(ctx, fileNames, localDirName, downloadOptions, listener, "")
}

// download downloads as Download does, the files' local paths taken
// relative to relativeTo where it is not empty, rather than to the names
// they were asked for by.
func (d *FileDownloader) download(ctx context.Context, fileNames []string, localDirName string,
	downloadOptions *DownloadOptions, listener FileDownloadListener, relativeTo string) ([]*Result, error) {
	options := currentOptions(d.options)
	if err := options.Validate(); err != nil {
		return nil, err
	}
	if downloadOptions == nil {
		downloadOptions = NewDefaultDownloadOptions()
	}
	if listener == nil {
		listener = &NoOpDownloadListener{}
	}
	job := &downloadJob{
		db:              d.db,
		log:             loggerOf(d.db),
		options:         options,
		downloadOptions: *downloadOptions,
		fileNames:       fileNames,
		relativeTo:      relativeTo,
		localDirName:    localDirName,
		listener:        listener,
	}
	return job.download(ctx)
}

// downloadJob is one download: its settings, and the listener told of it.
type downloadJob struct {
	db              *kinetica.Kinetica
	log             *zap.Logger
	options         FileHandlerOptions
	downloadOptions DownloadOptions
	fileNames       []string
	// relativeTo, if not empty, is the KiFS path every file's local path is
	// taken relative to, in place of the name it was asked for by
	relativeTo   string
	localDirName string
	listener     FileDownloadListener
	// localPaths is where each KiFS file found is saved
	localPaths map[string]string
}

func (j *downloadJob) download(ctx context.Context) ([]*Result, error) {
	fullFiles, multiPartFiles, refused, err := j.categorizeFilesBySize(ctx)
	if err != nil {
		return nil, err
	}

	j.log.Debug(fmt.Sprintf("Found %d full files and %d multi-part files to download",
		len(fullFiles), len(multiPartFiles)))

	results := append(refused, j.downloadMultiPartFiles(ctx, j.withoutExisting(multiPartFiles))...)
	results = append(results, j.downloadFullFiles(ctx, j.withoutExisting(fullFiles))...)

	if len(fullFiles) == 0 && len(multiPartFiles) == 0 {
		j.log.Warn("No files found to download ...")
	}

	// Report every failure together, rather than the first one only.
	if err := aggregateFailures(results); err != nil {
		return results, err
	}
	return results, nil
}

// categorizeFilesBySize sorts the files the names given name into those
// downloaded whole and those downloaded in parts, by size, with a /show/files
// request per name.
//
// Each file is planned to its local path (see downloadRelativePath), and
// once: a file named again, by another of the names given, is not
// downloaded twice. A file whose local path is another's, or would leave the
// local directory, is not downloaded, and gets a failed result, logged, so
// that neither file of one local name is written over the other.
func (j *downloadJob) categorizeFilesBySize(ctx context.Context) (fullFiles, multiPartFiles []string, refused []*Result, err error) {
	j.localPaths = make(map[string]string)
	savedFrom := make(map[string]string)
	refuse := func(fileName, message string) {
		j.log.Error(message)
		refused = append(refused, failureResult(fileName, OpModeDownload, message, nil))
	}

	for _, kifsPath := range j.fileNames {
		response, err := j.db.ShowFiles(ctx, &kinetica.ShowFilesRequest{Paths: []string{kifsPath}, Options: map[string]string{}})
		if err != nil {
			return nil, nil, nil, err
		}
		requested := kifsPath
		if j.relativeTo != "" {
			requested = j.relativeTo
		}
		for i, fileName := range response.FileNames {
			if _, planned := j.localPaths[fileName]; planned {
				continue
			}
			relative, err := downloadRelativePath(requested, fileName)
			if err != nil {
				refuse(fileName, err.Error())
				continue
			}
			local := j.underLocalDir(relative)
			if other, taken := savedFrom[local]; taken {
				refuse(fileName, fmt.Sprintf("KiFS file <%s> was not downloaded: its local file <%s> is the download of KiFS file <%s>",
					fileName, local, other))
				continue
			}
			savedFrom[local] = fileName
			j.localPaths[fileName] = local

			if int64At(response.Sizes, i) > j.options.FileSizeToSplit {
				multiPartFiles = append(multiPartFiles, fileName)
			} else {
				fullFiles = append(fullFiles, fileName)
			}
		}
	}
	return fullFiles, multiPartFiles, refused, nil
}

// withoutExisting returns the files to fetch, of those found: all of them
// when overwriting, and otherwise those with no local file yet.
//
// A file that exists locally is passed over with a warning, before any
// request is made for it: it is not fetched, gets no result, and the
// listener does not hear of it.
func (j *downloadJob) withoutExisting(kifsNames []string) []string {
	if j.downloadOptions.OverwriteExisting {
		return kifsNames
	}
	fetch := make([]string, 0, len(kifsNames))
	for _, kifsName := range kifsNames {
		if localFileExistsForDownload(j.localPath(kifsName)) {
			j.warnExists(kifsName)
			continue
		}
		fetch = append(fetch, kifsName)
	}
	return fetch
}

// warnExists warns that a file was not written over the local file it
// already has, naming the option that would have it overwritten.
func (j *downloadJob) warnExists(kifsName string) {
	j.log.Warn(fmt.Sprintf(
		"File <%s> exists in local directory <%s>; Use 'OverwriteExisting' to download and overwrite ",
		kifsName, j.localDirName))
}

// fileInfoFromServer returns the statistics of the files path names.
func (j *downloadJob) fileInfoFromServer(ctx context.Context, path string) ([]*KifsFileInfo, error) {
	response, err := j.db.ShowFiles(ctx, &kinetica.ShowFilesRequest{Paths: []string{path}, Options: map[string]string{}})
	if err != nil {
		return nil, err
	}
	infos := make([]*KifsFileInfo, 0, len(response.FileNames))
	for i, fileName := range response.FileNames {
		infos = append(infos, &KifsFileInfo{
			FileName:     fileName,
			FileSize:     int64At(response.Sizes, i),
			CreatedBy:    stringAt(response.Users, i),
			CreationTime: time.UnixMilli(int64At(response.CreationTimes, i)),
			Info:         map[string]string{},
		})
	}
	return infos, nil
}

// downloadMultiPartFiles downloads the multi-part files one at a time, each
// looked up again for its size first.
func (j *downloadJob) downloadMultiPartFiles(ctx context.Context, kifsNames []string) []*Result {
	results := make([]*Result, 0, len(kifsNames))
	for _, kifsName := range kifsNames {
		result := &Result{FileName: kifsName, IsMultiPart: true, OpMode: OpModeDownload}

		var message string
		var cause error
		infos, err := j.fileInfoFromServer(ctx, kifsName)
		switch {
		case err != nil:
			message = fmt.Sprintf("Failed to get file info for multi-part download <%s>: %s",
				kifsName, kinetica.ErrorMessage(err))
			cause = err
		case len(infos) == 0:
			message = fmt.Sprintf("Failed to get file info for multi-part download <%s>: %s",
				kifsName, firstOfEmptyText)
		default:
			size, err := j.downloadMultiPartFile(ctx, infos[0])
			if err != nil {
				message = fmt.Sprintf("Failed to download multi-part file <%s>: %s", kifsName, err.Error())
				cause = errors.Unwrap(err)
			} else {
				result.BytesTransferred = size
			}
		}

		if message == "" {
			// Success is logged at DEBUG only
			j.log.Debug("Downloaded multi-part file: " + kifsName)
			result.Successful = true
		} else {
			j.log.Error(message)
			result.Error = &messageError{message: message, cause: cause}
			result.ErrorMessage = message
		}
		results = append(results, result)
	}
	return results
}

// downloadFullFiles downloads the full files in batches, one batch at a
// time.
func (j *downloadJob) downloadFullFiles(ctx context.Context, kifsNames []string) []*Result {
	var results []*Result
	for _, batch := range j.createDownloadBatches(ctx, kifsNames) {
		results = append(results, j.downloadFullFileBatch(ctx, batch)...)
	}
	return results
}

// createDownloadBatches groups the full files into batches of up to the
// split size, each file's size looked up again. A file whose size cannot be
// looked up counts as empty, the failure logged.
func (j *downloadJob) createDownloadBatches(ctx context.Context, kifsNames []string) [][]string {
	sizes := make([]int64, 0, len(kifsNames))
	for _, kifsName := range kifsNames {
		var size int64
		response, err := j.db.ShowFiles(ctx, &kinetica.ShowFilesRequest{Paths: []string{kifsName}, Options: map[string]string{}})
		if err != nil {
			j.log.Error(kinetica.ErrorMessage(err))
		} else {
			size = int64At(response.Sizes, 0)
		}
		sizes = append(sizes, size)
	}
	return batchBySize(kifsNames, sizes, j.options.FileSizeToSplit)
}

// downloadFullFileBatch downloads a batch of full files in one request.
//
// A file that cannot be saved is recorded as a failure and the rest of the
// batch is still saved. If the request itself fails, every file in the
// batch fails with it. The listener hears of the files saved, if any.
func (j *downloadJob) downloadFullFileBatch(ctx context.Context, batch []string) []*Result {
	request := &kinetica.DownloadFilesRequest{
		FileNames:   batch,
		ReadOffsets: []int64{},
		ReadLengths: []int64{},
		Options:     map[string]string{},
	}

	var results []*Result

	response, err := j.downloadFiles(ctx, request)
	if err != nil {
		message := "Failed to download file batch: " + kinetica.ErrorMessage(err)
		j.log.Error(message)
		for _, kifsName := range batch {
			results = append(results, failureResult(kifsName, OpModeDownload, message, err))
		}
		return results
	}

	var savedNames []string
	for i, kifsName := range response.FileNames {
		// A name with no matching payload would otherwise drop out of the
		// report entirely, neither saved nor failed. Record it.
		if i >= len(response.FileData) {
			message := fmt.Sprintf("Server returned no data for file '%s'; it was not saved", kifsName)
			j.log.Error(message)
			results = append(results, failureResult(kifsName, OpModeDownload, message, nil))
			continue
		}

		// A file that came to exist locally while its batch was fetched,
		// overwriting being off, is left as it is and counts as saved,
		// after the warning saveFullFile logs.
		written, err := j.saveFullFile(kifsName, response.FileData[i])
		if err != nil {
			message := fmt.Sprintf("Failed to save downloaded file <%s>: %s", kifsName, err.Error())
			j.log.Error(message)
			results = append(results, failureResult(kifsName, OpModeDownload, message, errors.Unwrap(err)))
			continue
		}
		savedNames = append(savedNames, kifsName)
		result := NewSuccessResult(kifsName, OpModeDownload)
		result.BytesTransferred = written
		results = append(results, result)
	}

	if len(savedNames) > 0 {
		j.listener.OnFullFileDownload(savedNames)
	}
	return results
}

// localPath is where a KiFS file is saved: at the path categorizeFilesBySize
// planned for it, or, for a file it did not plan, under its bare name in the
// local directory (see kifsFileName).
func (j *downloadJob) localPath(kifsName string) string {
	if path, ok := j.localPaths[kifsName]; ok {
		return path
	}
	return j.underLocalDir(kifsFileName(kifsName))
}

// underLocalDir returns relative, a "/"-separated path, in the local
// directory, made absolute (see normalizeAbsolute).
func (j *downloadJob) underLocalDir(relative string) string {
	path := resolvePath(j.localDirName, filepath.FromSlash(relative))
	if absolute, err := normalizeAbsolute(path); err == nil {
		return absolute
	}
	return path
}

// makeParentDirs makes the directories a file downloaded to path goes in,
// below the local directory, where its KiFS path has subdirectories. The
// local directory itself is not made: a download into one that does not
// exist fails as writing the file fails.
func (j *downloadJob) makeParentDirs(path string) error {
	if !localDirExists(j.localDirName) {
		return nil
	}
	parent := parentOf(path)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return &messageError{
			message: fmt.Sprintf("Error creating local directory <%s>: %s", parent, ioFailureMessage(parent, err)),
			cause:   err,
		}
	}
	return nil
}

// localFileExistsForDownload reports whether a file is at path. A file whose
// existence cannot be determined is taken to exist.
func localFileExistsForDownload(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

// saveFullFile saves a whole file downloaded, returning the number of bytes
// written. Nothing is written when the file exists and overwriting is off; a
// warning says so. Such a file is not fetched in the first place (see
// withoutExisting), so this is one that came to exist since.
func (j *downloadJob) saveFullFile(kifsName string, data []byte) (int64, error) {
	path := j.localPath(kifsName)
	j.log.Debug(fmt.Sprintf("Writing downloaded KiFS file <%s> to <%s>", kifsFileName(kifsName), path))

	if localFileExistsForDownload(path) && !j.downloadOptions.OverwriteExisting {
		j.warnExists(kifsName)
		return 0, nil
	}

	if err := j.makeParentDirs(path); err != nil {
		return 0, err
	}
	// Written to a temporary file that takes the local file's place once
	// complete, so that a failed download leaves the local copy as it was
	if err := writeStaged(path, data, j.log); err != nil {
		return 0, &messageError{
			message: fmt.Sprintf("Error writing downloaded KiFS file <%s> to <%s>:  %s",
				kifsName, path, ioFailureMessage(path, err)),
			cause: err,
		}
	}
	return int64(len(data)), nil
}

// writeStaged writes data to path through a stagedFile.
func writeStaged(path string, data []byte, log *zap.Logger) error {
	staged, err := createStagedFile(path, log)
	if err != nil {
		return err
	}
	defer staged.release()
	if _, err := staged.partial.file.Write(data); err != nil {
		return err
	}
	return staged.commit()
}

// downloadMultiPartFile downloads a large file in parts. It returns the
// number of bytes written, or, on failure, an error with the failure's
// message.
//
// Nothing is downloaded when the local file exists and overwriting is off;
// such a file does not get this far unless it came to exist since the
// download looked (see withoutExisting). Otherwise the parts, numbered from
// 0, are written in order as they arrive to a temporary file beside the
// local one (see stagedFile), which takes its place once every part is in;
// the listener hears of each, and of the download's completion. If a part fails, or ctx is cancelled, the temporary
// file is deleted, and an existing local copy is left as it was. A part of
// another length than asked for fails too. A local file that cannot be
// written fails the download and is left as it is.
//
// Each part asks for the bytes left in the file, at most the split size.
func (j *downloadJob) downloadMultiPartFile(ctx context.Context, fileInfo *KifsFileInfo) (int64, error) {
	fileSize := fileInfo.FileSize
	// At least 1, as the options only accept a positive size; max keeps the
	// division safe regardless.
	partSize := max(j.options.FileSizeToSplit, 1)
	// The number of parts actually requested, rounded up, so a size that is
	// an exact multiple of the part size gets no empty last part.
	numParts := (fileSize + partSize - 1) / partSize

	localPath := j.localPath(fileInfo.FileName)

	j.log.Debug(fmt.Sprintf("Starting multi-part download: %s -> %s (%d parts)", fileInfo.FileName, localPath, numParts))

	if localFileExistsForDownload(localPath) && !j.downloadOptions.OverwriteExisting {
		j.warnExists(fileInfo.FileName)
		return 0, nil
	}

	if err := j.makeParentDirs(localPath); err != nil {
		j.log.Error(err.Error())
		return 0, err
	}
	staged, err := createStagedFile(localPath, j.log)
	if err != nil {
		message := ioFailureMessage(localPath, err)
		j.log.Error(message)
		return 0, &messageError{message: message, cause: err}
	}

	// From here on, any return before the file is complete deletes the
	// temporary file.
	defer staged.release()

	var written int64
	var parts []*Result
	for partNum := int64(0); partNum < numParts; partNum++ {
		offset := partNum * partSize
		length := min(fileSize-offset, partSize)
		partFailed := func(message string, cause error) error {
			return &messageError{message: fmt.Sprintf("Could not complete download part #%d : %s", partNum, message), cause: cause}
		}

		request := &kinetica.DownloadFilesRequest{
			FileNames:   []string{fileInfo.FileName},
			ReadOffsets: []int64{offset},
			ReadLengths: []int64{length},
			Options:     map[string]string{},
		}
		response, err := j.downloadFiles(ctx, request)
		if err != nil {
			j.log.Error(kinetica.ErrorMessage(err))
			message := fmt.Sprintf("Could not complete download part #%d for file <%s> : %s",
				partNum, fileInfo.FileName, kinetica.ErrorMessage(err))
			j.log.Error(message)
			return 0, &messageError{message: message, cause: err}
		}

		// A response with no data for the part fails the download.
		if len(response.FileData) == 0 {
			return 0, partFailed(firstOfEmptyText, nil)
		}
		data := response.FileData[0]

		// A part of another length than asked for, from a file changed since
		// it was listed, would leave the parts after it out of place, and the
		// file corrupt: it fails the download.
		if int64(len(data)) != length {
			return 0, partFailed(fmt.Sprintf("the server sent %d bytes where %d were asked for", len(data), length), nil)
		}

		// Written where the previous part ended.
		if _, err := staged.partial.file.Write(data); err != nil {
			return 0, partFailed(ioFailureMessage(localPath, err), err)
		}
		written += int64(len(data))

		downloadInfo := &MultiPartDownloadInfo{
			FileName:           fileInfo.FileName,
			ReadOffset:         offset,
			ReadLength:         length,
			DownloadPartNumber: partNum,
			TotalParts:         numParts,
		}
		result := NewMultiPartDownloadResult(fileInfo.FileName, downloadInfo, true, nil)
		result.BytesTransferred = int64(len(data))
		parts = append(parts, result)
		j.listener.OnPartDownload(result)
	}

	// A write error can also surface on close; it is a failed write, and the
	// temporary file is deleted as for any other.
	if err := staged.commit(); err != nil {
		return 0, &messageError{message: ioFailureMessage(localPath, err), cause: err}
	}

	j.listener.OnMultiPartDownloadComplete(parts)
	return written, nil
}

// downloadFiles sends a /download/files request, failing at once, without
// sending it, if ctx has ended.
func (j *downloadJob) downloadFiles(ctx context.Context, request *kinetica.DownloadFilesRequest) (*kinetica.DownloadFilesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return j.db.DownloadFiles(ctx, request)
}

// batchBySize groups whole files to download into batches: each file joins
// the batch being filled; one that takes the batch past split starts the
// next batch, and a batch that reaches split exactly is closed with it. A
// file larger than split goes in a batch of its own.
func batchBySize(names []string, sizes []int64, split int64) [][]string {
	var batches [][]string
	var batch []string
	var sum int64
	for i, name := range names {
		size := sizes[i]
		if len(batch) > 0 && sum+size > split {
			batches = append(batches, batch)
			batch = nil
			sum = 0
		}
		batch = append(batch, name)
		sum += size
		if sum >= split {
			batches = append(batches, batch)
			batch = nil
			sum = 0
		}
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches
}

// stagedFile is a downloaded file being written: a temporary file beside
// the local file it is for, .<name>.<uuid>.download, which takes the local
// file's place, by a rename, once it is complete. Until then an existing
// local copy is left as it was, and the temporary file is deleted if the
// download fails or is cancelled, so that a failed download never destroys
// the copy it was to replace.
//
// A local file replaced keeps its permissions, and a link to a file is
// written through, the file it links to replaced.
type stagedFile struct {
	// partial is the temporary file, deleted unless kept
	partial *partialFile
	// target is the file the temporary file replaces
	target string
}

// createStagedFile creates the temporary file for target. It fails where
// target exists and cannot be written, as a read-only file or a directory:
// such a file is not replaced.
func createStagedFile(target string, log *zap.Logger) (*stagedFile, error) {
	mode := os.FileMode(0o666)
	_, err := os.Stat(target)
	existed := err == nil
	if existed {
		existing, err := os.OpenFile(target, os.O_WRONLY, 0)
		if err != nil {
			return nil, err
		}
		info, err := existing.Stat()
		existing.Close()
		if err != nil {
			return nil, err
		}
		mode = info.Mode().Perm()
		// A link is written through: the file it links to is replaced
		if link, err := os.Lstat(target); err == nil && link.Mode()&os.ModeSymlink != 0 {
			if resolved, err := filepath.EvalSymlinks(target); err == nil {
				target = resolved
			}
		}
	}

	temp := resolvePath(parentOf(target), "."+filepath.Base(target)+"."+strings.ReplaceAll(uuid.NewString(), "-", "")+".download")
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return nil, err
	}
	// The mode given to the open is narrowed by the umask
	if existed {
		if err := file.Chmod(mode); err != nil {
			file.Close()
			os.Remove(temp)
			return nil, err
		}
	}
	return &stagedFile{partial: &partialFile{path: temp, file: file, log: log}, target: target}, nil
}

// commit closes the temporary file and puts it in the local file's place. A
// failed rename is reported on the local file.
func (s *stagedFile) commit() error {
	if err := s.partial.close(); err != nil {
		return err
	}
	if err := os.Rename(s.partial.path, s.target); err != nil {
		var linkErr *os.LinkError
		if errors.As(err, &linkErr) {
			err = &fs.PathError{Op: "rename", Path: s.target, Err: linkErr.Err}
		}
		return err
	}
	s.partial.keep()
	return nil
}

// release deletes the temporary file, unless it was committed.
func (s *stagedFile) release() {
	s.partial.release()
}

// partialFile is a download's temporary file while it is being written.
// Unless kept, release closes and deletes it, so a failed or cancelled
// download never leaves a partial file behind.
type partialFile struct {
	path   string
	file   *os.File
	log    *zap.Logger
	closed bool
	kept   bool
}

// close closes the file, once.
func (p *partialFile) close() error {
	if p.closed || p.file == nil {
		return nil
	}
	p.closed = true
	return p.file.Close()
}

// keep keeps the file: the download completed.
func (p *partialFile) keep() {
	p.kept = true
}

// release deletes the file unless it was kept. A file already gone is not
// an error; any other failure to delete it is logged.
func (p *partialFile) release() {
	if p.kept {
		return
	}
	_ = p.close()
	err := os.Remove(p.path)
	switch {
	case err == nil:
		p.log.Debug("Cleaned up partial download file: " + p.path)
	case errors.Is(err, fs.ErrNotExist):
	default:
		p.log.Error(fmt.Sprintf("Failed to clean up partial download file <%s>: %s", p.path, ioFailureMessage(p.path, err)))
	}
}

// firstOfEmptyText is the error text for the first entry of a list in an
// answer that is empty: Go's runtime wording of the index out of range.
const firstOfEmptyText = "index out of range [0] with length 0"

// int64At returns values[i], or 0 if there is no such element.
func int64At(values []int64, i int) int64 {
	if i < len(values) {
		return values[i]
	}
	return 0
}

// stringAt returns values[i], or "" if there is no such element.
func stringAt(values []string, i int) string {
	if i < len(values) {
		return values[i]
	}
	return ""
}
