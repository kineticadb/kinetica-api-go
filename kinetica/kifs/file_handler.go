package kifs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
	"go.uber.org/zap"
)

// FileHandler is the main entry point for KiFS file operations. It uploads,
// downloads, ingests and manages files and directories.
//
// A FileHandler holds no state between calls but its options, so one can be
// used by several goroutines at once, as long as its options are not changed
// while a transfer runs (see NewFileHandlerWithOptions). Each upload and
// download makes its own requests; the listener given to one is called from
// the goroutine that called it.
type FileHandler struct {
	db      *kinetica.Kinetica
	options *FileHandlerOptions
}

// NewFileHandler creates a new FileHandler with default options.
func NewFileHandler(db *kinetica.Kinetica) *FileHandler {
	return NewFileHandlerWithOptions(db, nil)
}

// NewFileHandlerWithOptions creates a new FileHandler with the options
// given, or new default options if nil.
//
// The handler keeps the options object itself, not a copy, and GetOptions
// returns it: a change made to it afterwards applies to the transfers started
// after the change. Each transfer takes the values as they are when it starts,
// and checks them then (see FileHandlerOptions.Validate). The options must not
// be changed while a transfer runs on another goroutine.
func NewFileHandlerWithOptions(db *kinetica.Kinetica, options *FileHandlerOptions) *FileHandler {
	if options == nil {
		options = NewDefaultFileHandlerOptions()
	}
	return &FileHandler{db: db, options: options}
}

func (h *FileHandler) log() *zap.Logger {
	return loggerOf(h.db)
}

// currentOptions returns a copy of options as they are now, or the default
// options if nil: what a transfer starting now uses throughout.
func currentOptions(options *FileHandlerOptions) FileHandlerOptions {
	if options == nil {
		return *NewDefaultFileHandlerOptions()
	}
	return *options
}

// ============================================================================
// Upload Operations
// ============================================================================

// Upload uploads a local file, or the files a glob pattern matches, to a
// KiFS directory, with the default upload options. See
// UploadFilesWithOptions.
func (h *FileHandler) Upload(ctx context.Context, fileName string, remoteDirName string) ([]*Result, error) {
	return h.UploadFilesWithOptions(ctx, []string{fileName}, remoteDirName, nil, nil)
}

// UploadWithOptions uploads a local file, or the files a glob pattern
// matches, to a KiFS directory with options and a listener. See
// UploadFilesWithOptions.
func (h *FileHandler) UploadWithOptions(ctx context.Context, fileName string, remoteDirName string,
	options *UploadOptions, listener FileUploadListener) ([]*Result, error) {
	return h.UploadFilesWithOptions(ctx, []string{fileName}, remoteDirName, options, listener)
}

// UploadFiles uploads local files to a KiFS directory with the default
// upload options. See UploadFilesWithOptions.
func (h *FileHandler) UploadFiles(ctx context.Context, fileNames []string, remoteDirName string) ([]*Result, error) {
	return h.UploadFilesWithOptions(ctx, fileNames, remoteDirName, nil, nil)
}

// UploadFilesWithOptions uploads local files to a KiFS directory.
//
// Each name is a local file, a local directory or a glob pattern (*, **, ?,
// [...], [!...], {a,b}). A name that exists is taken as it is written,
// whatever characters it holds: q[1].csv is the file of that name when
// there is one, and a pattern only when there is not. On Windows a
// backslash separates path components; elsewhere it escapes the next
// character of a pattern. A file given by name is uploaded alone, to
// <remoteDirName>/<its name>. A directory given by name uploads its files
// as <directory>/* does. The files a pattern or a directory finds are
// uploaded to <remoteDirName>/<their path below the directory searched>;
// with options.Recursive (the default), those in its subdirectories too.
// See UploadOptions.Recursive.
//
// Before anything is uploaded, the call fails, in this order:
//
//   - if the remote directory does not exist (a kinetica.KindAPI error);
//   - if no name is given, a name is empty, or a file named (with none of
//     *, ?, [ and {) does not exist (kinetica.KindConfig errors);
//   - if a pattern is not valid, with a kinetica.KindConfig error caused by
//     a *GlobSyntaxError;
//   - if any name cannot be resolved to local files: a pattern that matches
//     no file, a directory that holds none, or a directory, given or
//     searched, that cannot be read. One kinetica.KindConfig error names
//     every such name of the call, a line each, with what is wrong with it
//     (for a directory that cannot be read, the text of the error reading
//     it, such as "open <dir>: permission denied", which is among the
//     error's causes);
//   - if two different local files would be uploaded to the same KiFS path
//     (say, /a/x.csv and /b/x.csv), with a kinetica.KindConfig error naming
//     the path and the files.
//
// The same local file named or matched more than once is uploaded once.
//
// Files larger than the split size are uploaded in parts, one file at a time,
// and the others in batches of up to the split size, several batches at a
// time. A failure does not stop the rest. The results are one per multi-part
// file, named by its local path; one per batch of whole files sent, listing
// them in FullFileNames; and one per file that could not be read. A batch
// whose request failed lists its files as one that went up does, and its
// message names them: none of them was uploaded. The failures are returned
// together as one kinetica.KindAPI error, a line each, along with every
// result.
//
// The listener, if not nil, hears of the upload's progress from this
// goroutine; see FileUploadListener.
func (h *FileHandler) UploadFilesWithOptions(ctx context.Context, fileNames []string, remoteDirName string,
	options *UploadOptions, listener FileUploadListener) ([]*Result, error) {
	handlerOptions := currentOptions(h.options)
	if err := handlerOptions.Validate(); err != nil {
		return nil, err
	}

	// Validate remote directory exists
	exists, err := h.KifsDirectoryExists(ctx, remoteDirName)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, kinetica.NewError(kinetica.KindAPI, "Remote directory does not exist")
	}

	// Validate that explicit files exist. A name with a glob character
	// passes this check and is resolved below, where one that names or
	// matches nothing is refused with every other such name.
	if len(fileNames) == 0 {
		return nil, kinetica.NewError(kinetica.KindConfig, "List of local files to upload cannot be null or empty")
	}
	for _, fileName := range fileNames {
		if fileName == "" {
			return nil, kinetica.NewError(kinetica.KindConfig, "Name of local file to upload cannot be null or empty")
		}
	}
	if missing := missingLocalFiles(fileNames); len(missing) > 0 {
		// The list of names goes inside a second pair of brackets
		return nil, kinetica.NewError(kinetica.KindConfig, fmt.Sprintf(
			"Input files [[%s]] not found (patterns must match valid Glob syntax)", strings.Join(missing, ", ")))
	}

	job := newUploadJob(h.db, handlerOptions, remoteDirName, options, listener)
	locals, remotes, err := job.resolve(fileNames)
	if err != nil {
		return nil, err
	}
	return job.uploadResolved(ctx, locals, remotes)
}

// missingLocalFiles returns the names that localFileExists rejects, in order.
func missingLocalFiles(fileNames []string) []string {
	var missing []string
	for _, fileName := range fileNames {
		if !localFileExists(fileName) {
			missing = append(missing, fileName)
		}
	}
	return missing
}

// ============================================================================
// Download Operations
// ============================================================================

// Download downloads a KiFS file into an existing local directory with the
// default download options. See DownloadFilesWithOptions.
func (h *FileHandler) Download(ctx context.Context, fileName string, localDirName string) ([]*Result, error) {
	return h.DownloadFilesWithOptions(ctx, []string{fileName}, localDirName, nil, nil)
}

// DownloadWithOptions downloads a KiFS file into an existing local directory
// with options and a listener. See DownloadFilesWithOptions.
func (h *FileHandler) DownloadWithOptions(ctx context.Context, fileName string, localDirName string,
	options *DownloadOptions, listener FileDownloadListener) ([]*Result, error) {
	return h.DownloadFilesWithOptions(ctx, []string{fileName}, localDirName, options, listener)
}

// DownloadFiles downloads KiFS files into an existing local directory with
// the default download options. See DownloadFilesWithOptions.
func (h *FileHandler) DownloadFiles(ctx context.Context, fileNames []string, localDirName string) ([]*Result, error) {
	return h.DownloadFilesWithOptions(ctx, fileNames, localDirName, nil, nil)
}

// DownloadFilesWithOptions downloads KiFS files into an existing local
// directory.
//
// Before anything is downloaded, the call fails with a kinetica.KindConfig
// error if the local directory name is empty, no file name is given, a file
// name is empty, or the local directory does not exist; it is not created.
//
// Each name (a file, a directory or a KiFS wildcard) is looked up with
// /show/files, and every file found is downloaded: those larger than the
// split size in parts, one at a time, the others in batches of up to the
// split size. Each file keeps its path below the KiFS path it was asked for
// by: downloading dir saves dir/a.csv as <localDirName>/a.csv and
// dir/sub/x.csv as <localDirName>/sub/x.csv, making the subdirectory, so
// that two files of one name in different subdirectories do not collide. A
// file asked for by its own name, or by a wildcard, goes relative to the
// directory holding the name. A file named twice is downloaded once. A file
// whose local path another file of the download already has, or whose name has
// a ".." component, is not downloaded, and fails with a message saying so. An
// existing local file is overwritten only with options.OverwriteExisting (the
// default); otherwise it is left as it is and not fetched at all: a warning
// is logged, and the file gets no result and no call to the listener.
// Each file is written to a temporary file beside its local file, which takes
// its place once complete, so a download that fails leaves an existing local
// copy as it was.
//
// A failure does not stop the rest: there is a result per file fetched or
// refused, named by its KiFS path, the files refused first, then the
// multi-part files, and
// the failures are returned together as one kinetica.KindAPI error, a line
// each, along with every result. A failed lookup fails the download before
// anything is fetched.
//
// The listener, if not nil, hears of the download's progress from this
// goroutine; see FileDownloadListener.
func (h *FileHandler) DownloadFilesWithOptions(ctx context.Context, fileNames []string, localDirName string,
	options *DownloadOptions, listener FileDownloadListener) ([]*Result, error) {
	return h.downloadFiles(ctx, fileNames, localDirName, options, listener, "")
}

// downloadFiles downloads as DownloadFilesWithOptions does, the files'
// local paths taken relative to relativeTo where it is not empty.
func (h *FileHandler) downloadFiles(ctx context.Context, fileNames []string, localDirName string,
	options *DownloadOptions, listener FileDownloadListener, relativeTo string) ([]*Result, error) {
	handlerOptions := currentOptions(h.options)
	if err := handlerOptions.Validate(); err != nil {
		return nil, err
	}
	if localDirName == "" {
		return nil, kinetica.NewError(kinetica.KindConfig, "Local directory name is null or empty")
	}
	// The file names are checked before the local directory
	if len(fileNames) == 0 {
		return nil, kinetica.NewError(kinetica.KindConfig, "List of KiFS file names cannot be null or empty")
	}
	for _, fileName := range fileNames {
		if fileName == "" {
			return nil, kinetica.NewError(kinetica.KindConfig, "KiFS file name cannot be null or empty")
		}
	}
	if !localDirExists(localDirName) {
		return nil, kinetica.NewError(kinetica.KindConfig, fmt.Sprintf("Local directory %s does not exist", localDirName))
	}

	downloader := &FileDownloader{db: h.db, options: &handlerOptions}
	return downloader.download(ctx, fileNames, localDirName, options, listener, relativeTo)
}

// DownloadDir downloads every file of a KiFS directory into an existing
// local directory with the default download options. See
// DownloadDirWithOptions.
func (h *FileHandler) DownloadDir(ctx context.Context, remoteDirName string, localDirName string) ([]*Result, error) {
	return h.DownloadDirWithOptions(ctx, remoteDirName, localDirName, nil, nil)
}

// DownloadDirWithOptions downloads every file of a KiFS directory into an
// existing local directory.
//
// It fails with a kinetica.KindConfig error if the local directory does not
// exist, and with the server's error if the directory cannot be listed. An
// empty directory gives no results. Otherwise the files listed are
// downloaded as DownloadFilesWithOptions downloads them, each keeping its
// path below remoteDirName, as when the directory itself is named.
func (h *FileHandler) DownloadDirWithOptions(ctx context.Context, remoteDirName string, localDirName string,
	options *DownloadOptions, listener FileDownloadListener) ([]*Result, error) {
	if !localDirExists(localDirName) {
		return nil, kinetica.NewError(kinetica.KindConfig, fmt.Sprintf("Local directory %s does not exist", localDirName))
	}

	response, err := h.db.ShowFiles(ctx, &kinetica.ShowFilesRequest{Paths: []string{remoteDirName}, Options: map[string]string{}})
	if err != nil {
		return nil, err
	}
	if len(response.FileNames) == 0 {
		return []*Result{}, nil
	}
	return h.downloadFiles(ctx, response.FileNames, localDirName, options, listener, remoteDirName)
}

// ============================================================================
// Ingest
// ============================================================================

// Ingest uploads local files and inserts their records into tableName.
//
// The files, which may be glob patterns, are uploaded to a directory of
// their own under the user's KiFS home directory, ~/<uuid>, with the default
// upload and handler options; inserted from there with
// /insert/records/fromfiles and the options given (nil for none); and the
// files staged there are deleted afterwards, whatever happened, with
// /delete/files for ~/<uuid>/*. (KiFS keeps them in the home directory, with
// <uuid>/... as part of their names, so there is no directory to delete.)
//
// Each file is inserted once, however many names matched it. A file given
// by name stages and inserts only that file; a pattern, or a directory
// given by name, every file it found, those in subdirectories by their path
// below the directory searched. The names are resolved as
// UploadFilesWithOptions resolves them.
//
// It fails with a kinetica.KindConfig error if no file is named, a name is
// empty, or a file named (with none of *, ?, [ and {) does not exist. If
// the names cannot be resolved, or two different local files would be
// staged at the same path, nothing is uploaded and it returns the
// IngestResult describing the failure along with a kinetica.KindAPI error
// carrying the message, and caused by the error, an upload gives for it. If
// the upload or the insert fails, it returns the IngestResult describing
// the failure along with a kinetica.KindAPI error carrying its message.
func (h *FileHandler) Ingest(ctx context.Context, fileNames []string, tableName string,
	ingestOptions *IngestOptions, tableCreationOptions *TableCreationOptions) (*IngestResult, error) {
	if len(fileNames) == 0 {
		return nil, kinetica.NewError(kinetica.KindConfig, "List of files to ingest cannot be null or empty")
	}
	for _, fileName := range fileNames {
		if fileName == "" {
			return nil, kinetica.NewError(kinetica.KindConfig, "Name of file to ingest cannot be null or empty")
		}
	}
	if missing := missingLocalFiles(fileNames); len(missing) > 0 {
		// The list of names goes inside a second pair of brackets
		return nil, kinetica.NewError(kinetica.KindConfig, fmt.Sprintf(
			"Input file names [[%s]] to ingest are not found ", strings.Join(missing, ", ")))
	}

	ingestor := &ingestJob{
		db:                   h.db,
		log:                  h.log(),
		tableName:            tableName,
		fileNames:            fileNames,
		ingestOptions:        ingestOptions,
		tableCreationOptions: tableCreationOptions,
	}
	result := ingestor.ingestFromFiles(ctx)
	if result.Err != nil {
		return result, &kinetica.Error{Kind: kinetica.KindAPI, Msg: result.ErrorMessage, Cause: result.Err}
	}
	return result, nil
}

// IngestFromKifs inserts the records of files already in KiFS into
// tableName, with /insert/records/fromfiles and the options given (nil for
// none). Each path is a KiFS path with the kifs:// prefix.
//
// If the insert fails, it returns the IngestResult describing the failure
// along with a kinetica.KindAPI error carrying its message, as Ingest does.
func (h *FileHandler) IngestFromKifs(ctx context.Context, kifsFilePaths []string, tableName string,
	ingestOptions *IngestOptions, tableCreationOptions *TableCreationOptions) (*IngestResult, error) {
	response, err := h.db.InsertRecordsFromFiles(ctx, &kinetica.InsertRecordsFromFilesRequest{
		TableName:          tableName,
		Filepaths:          kifsFilePaths,
		ModifyColumns:      map[string]map[string]string{},
		CreateTableOptions: tableCreationOptions.ToMap(),
		Options:            ingestOptions.ToMap(),
	})
	if err != nil {
		result := newIngestResult(nil, err)
		return result, &kinetica.Error{Kind: kinetica.KindAPI, Msg: result.ErrorMessage, Cause: err}
	}
	return newIngestResult(response, nil), nil
}

// ============================================================================
// File Management Operations
// ============================================================================

// DeleteFiles deletes the given KiFS files, without an error for those that
// do not exist when noErrorIfNotExists is set.
func (h *FileHandler) DeleteFiles(ctx context.Context, fileNames []string, noErrorIfNotExists bool) error {
	_, err := h.db.DeleteFiles(ctx, &kinetica.DeleteFilesRequest{
		FileNames: fileNames,
		Options:   map[string]string{"no_error_if_not_exists": boolToString(noErrorIfNotExists)},
	})
	return err
}

// DeleteFilesInDir deletes the files in a KiFS directory.
//
// An empty directory name fails with a kinetica.KindConfig error before any
// request is made. With noErrorIfNotExists, the directory is first asked
// for by name with /show/directories, and one the server does not list is
// passed over: nothing is deleted and nil is returned. Only a missing
// directory is passed over so; a failed request is returned whatever the
// flag, as an outage is not a directory with nothing to delete.
//
// The directory's files are then listed with /show/files and deleted with
// one /delete/files request, sent even when there are none. A failure to list
// them is returned.
func (h *FileHandler) DeleteFilesInDir(ctx context.Context, remoteDirName string, noErrorIfNotExists bool) error {
	if remoteDirName == "" {
		return kinetica.NewError(kinetica.KindConfig, "KiFS directory name cannot be empty")
	}

	if noErrorIfNotExists {
		listing, err := h.db.ShowDirectories(ctx, &kinetica.ShowDirectoriesRequest{
			DirectoryName: remoteDirName,
			Options:       map[string]string{},
		})
		if err != nil {
			return err
		}
		if !listsKifsPath(listing.Directories, remoteDirName) {
			return nil
		}
	}

	response, err := h.db.ShowFiles(ctx, &kinetica.ShowFilesRequest{Paths: []string{remoteDirName}, Options: map[string]string{}})
	if err != nil {
		return err
	}
	return h.DeleteFiles(ctx, response.FileNames, noErrorIfNotExists)
}

// ShowFiles returns statistics about the given KiFS files and/or
// directories, with one /show/files request. It fails with a
// kinetica.KindConfig error if no path is given.
func (h *FileHandler) ShowFiles(ctx context.Context, remotePaths []string) ([]*KifsFileInfo, error) {
	if len(remotePaths) == 0 {
		return nil, kinetica.NewError(kinetica.KindConfig, "List of KiFS directory names cannot be null or empty list")
	}

	response, err := h.db.ShowFiles(ctx, &kinetica.ShowFilesRequest{Paths: remotePaths, Options: map[string]string{}})
	if err != nil {
		return nil, err
	}

	// Each file gets the answer's info, never nil: an empty map where the
	// answer has none.
	info := response.Info
	if info == nil {
		info = map[string]string{}
	}
	files := make([]*KifsFileInfo, 0, len(response.FileNames))
	for i, name := range response.FileNames {
		files = append(files, &KifsFileInfo{
			FileName:     name,
			FileSize:     int64At(response.Sizes, i),
			CreatedBy:    stringAt(response.Users, i),
			CreationTime: time.UnixMilli(int64At(response.CreationTimes, i)),
			Info:         info,
		})
	}
	return files, nil
}

// ============================================================================
// Directory Operations
// ============================================================================

// CreateDirectory creates a KiFS directory, without an error if it exists
// when noErrorIfExists is set.
func (h *FileHandler) CreateDirectory(ctx context.Context, remoteDirName string, noErrorIfExists bool) error {
	_, err := h.db.CreateDirectory(ctx, &kinetica.CreateDirectoryRequest{
		DirectoryName: remoteDirName,
		Options:       map[string]string{"no_error_if_exists": boolToString(noErrorIfExists)},
	})
	return err
}

// DeleteDirectory deletes a KiFS directory, with everything in it when
// recursive is set, and without an error if it does not exist when
// noErrorIfNotExists is set.
func (h *FileHandler) DeleteDirectory(ctx context.Context, remoteDirName string, recursive bool, noErrorIfNotExists bool) error {
	_, err := h.db.DeleteDirectory(ctx, &kinetica.DeleteDirectoryRequest{
		DirectoryName: remoteDirName,
		Options: map[string]string{
			"recursive":              boolToString(recursive),
			"no_error_if_not_exists": boolToString(noErrorIfNotExists),
		},
	})
	return err
}

// ShowDirectories returns statistics about the given KiFS directories, one
// entry for each. See ShowDirectoriesWithOptions.
func (h *FileHandler) ShowDirectories(ctx context.Context, remoteDirNames []string) ([]*KifsDirectoryInfo, error) {
	return h.ShowDirectoriesWithOptions(ctx, remoteDirNames, map[string]string{})
}

// ShowDirectoriesWithOptions returns statistics about the given KiFS
// directories, one entry for each, passing options to each
// /show/directories request.
//
// Each entry is the first the server gives for the name; one that gives
// none fails with a kinetica.KindAPI error, "index out of range [0] with
// length 0". It fails with a kinetica.KindConfig error if no name is given or,
// on reaching it, a name is blank. Use ShowDirectory or ShowAllDirectories for
// every entry.
func (h *FileHandler) ShowDirectoriesWithOptions(ctx context.Context, remoteDirNames []string,
	options map[string]string) ([]*KifsDirectoryInfo, error) {
	if len(remoteDirNames) == 0 {
		return nil, kinetica.NewError(kinetica.KindConfig, "Set of KiFS directory names cannot be null or empty")
	}

	dirs := make([]*KifsDirectoryInfo, 0, len(remoteDirNames))
	for _, dirName := range remoteDirNames {
		if trimsToEmpty(dirName) {
			return nil, kinetica.NewError(kinetica.KindConfig,
				"Set of KiFS directory names cannot contain null or empty directory name")
		}

		response, err := h.db.ShowDirectories(ctx, &kinetica.ShowDirectoriesRequest{
			DirectoryName: dirName,
			Options:       copyOptions(options),
		})
		if err != nil {
			return nil, err
		}

		// The first entry of each answer is taken, which fails on an empty
		// list
		for _, length := range []int{len(response.Directories), len(response.Users),
			len(response.Permissions), len(response.CreationTimes)} {
			if length == 0 {
				return nil, kinetica.NewError(kinetica.KindAPI, firstOfEmptyText)
			}
		}
		dirs = append(dirs, &KifsDirectoryInfo{
			KifsPath:     response.Directories[0],
			CreatedBy:    response.Users[0],
			Permission:   response.Permissions[0],
			CreationTime: time.UnixMilli(response.CreationTimes[0]),
		})
	}
	return dirs, nil
}

// ShowDirectory returns statistics about a KiFS directory: every entry
// /show/directories gives for it. See ShowDirectoryWithOptions.
func (h *FileHandler) ShowDirectory(ctx context.Context, remoteDirName string) ([]*KifsDirectoryInfo, error) {
	return h.ShowDirectoryWithOptions(ctx, remoteDirName, map[string]string{})
}

// ShowDirectoryWithOptions returns statistics about a KiFS directory, every
// entry /show/directories gives for it, passing options to the request. It
// fails with a kinetica.KindConfig error if the name is empty.
func (h *FileHandler) ShowDirectoryWithOptions(ctx context.Context, remoteDirName string,
	options map[string]string) ([]*KifsDirectoryInfo, error) {
	if remoteDirName == "" {
		return nil, kinetica.NewError(kinetica.KindConfig, "KiFS directory name [remoteDirName] cannot be null or empty")
	}
	return h.directories(ctx, remoteDirName, options)
}

// ShowAllDirectories returns statistics about every KiFS directory. See
// ShowAllDirectoriesWithOptions.
func (h *FileHandler) ShowAllDirectories(ctx context.Context) ([]*KifsDirectoryInfo, error) {
	return h.ShowAllDirectoriesWithOptions(ctx, map[string]string{})
}

// ShowAllDirectoriesWithOptions returns statistics about every KiFS
// directory, passing options to /show/directories.
func (h *FileHandler) ShowAllDirectoriesWithOptions(ctx context.Context, options map[string]string) ([]*KifsDirectoryInfo, error) {
	return h.directories(ctx, "", options)
}

// directories returns every entry /show/directories gives for directoryName.
func (h *FileHandler) directories(ctx context.Context, directoryName string, options map[string]string) ([]*KifsDirectoryInfo, error) {
	response, err := h.db.ShowDirectories(ctx, &kinetica.ShowDirectoriesRequest{
		DirectoryName: directoryName,
		Options:       copyOptions(options),
	})
	if err != nil {
		return nil, err
	}

	dirs := make([]*KifsDirectoryInfo, 0, len(response.Directories))
	for i, directory := range response.Directories {
		dirs = append(dirs, &KifsDirectoryInfo{
			KifsPath:     directory,
			CreatedBy:    stringAt(response.Users, i),
			CreationTime: time.UnixMilli(int64At(response.CreationTimes, i)),
			Permission:   stringAt(response.Permissions, i),
		})
	}
	return dirs, nil
}

// ============================================================================
// File Existence Checks
// ============================================================================

// KifsDirectoryExists reports whether a KiFS directory exists. It does when
// /show/directories, asked for the name, lists it. The user's home directory
// may be given as "~"; the server lists it under its full name, "~" followed
// by the user name. An empty name and a failed request are logged and
// reported as false; the error is not nil only when ctx has ended.
func (h *FileHandler) KifsDirectoryExists(ctx context.Context, dirName string) (bool, error) {
	if dirName == "" {
		h.log().Error("KiFS directory name cannot be null or empty")
		return false, nil
	}

	response, err := h.db.ShowDirectories(ctx, &kinetica.ShowDirectoriesRequest{DirectoryName: dirName, Options: map[string]string{}})
	if err != nil {
		return false, h.existenceCheckFailed(ctx, err)
	}
	return listsKifsPath(response.Directories, dirName), nil
}

// KifsDirectoriesExist reports whether each of the given KiFS directories
// exists, with a single /show/directories request listing every directory.
// The home directory given as "~" is asked for by name, with a request of
// its own, as KifsDirectoryExists asks: the listing of every directory may
// hold other users' home directories. An empty list and a failed request are
// logged, and every name is then reported as not existing; the error is not
// nil only when ctx has ended.
func (h *FileHandler) KifsDirectoriesExist(ctx context.Context, dirNames []string) (map[string]bool, error) {
	result := make(map[string]bool, len(dirNames))
	for _, name := range dirNames {
		result[name] = false
	}
	if len(dirNames) == 0 {
		h.log().Error("List of Directory names cannot be null or empty")
		return result, nil
	}

	response, err := h.db.ShowDirectories(ctx, &kinetica.ShowDirectoriesRequest{DirectoryName: "", Options: map[string]string{}})
	if err != nil {
		return result, h.existenceCheckFailed(ctx, err)
	}
	existing := make(map[string]bool, len(response.Directories))
	for _, directory := range response.Directories {
		existing[directory] = true
	}
	for _, name := range dirNames {
		if !isUnderUserHome(name) {
			result[name] = existing[name]
			continue
		}
		exists, err := h.KifsDirectoryExists(ctx, name)
		if err != nil {
			for other := range result {
				result[other] = false
			}
			return result, err
		}
		result[name] = exists
	}
	return result, nil
}

// KifsFileExists reports whether a KiFS file exists. It does when
// /show/files, asked for the name, lists it. A file in the user's home
// directory may be given as "~/..."; the server lists it under the
// directory's full name, "~" followed by the user name. An empty name and a
// failed request are logged and reported as false; the error is not nil only
// when ctx has ended.
func (h *FileHandler) KifsFileExists(ctx context.Context, fileName string) (bool, error) {
	if fileName == "" {
		h.log().Error("KiFS file name cannot be null")
		return false, nil
	}

	response, err := h.db.ShowFiles(ctx, &kinetica.ShowFilesRequest{Paths: []string{fileName}, Options: map[string]string{}})
	if err != nil {
		return false, h.existenceCheckFailed(ctx, err)
	}
	return listsKifsPath(response.FileNames, fileName), nil
}

// existenceCheckFailed logs the failure of an existence check's request,
// with its message, which makes the answer false. It returns ctx's error if
// ctx has ended, since the answer then says nothing, and nil otherwise.
func (h *FileHandler) existenceCheckFailed(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	h.log().Error(kinetica.ErrorMessage(err))
	return nil
}

// ============================================================================
// Convenience Methods
// ============================================================================

// GetDB returns the underlying Kinetica client.
func (h *FileHandler) GetDB() *kinetica.Kinetica {
	return h.db
}

// GetOptions returns the handler's options: the object itself, so a change
// made through it applies to the transfers started afterwards. See
// NewFileHandlerWithOptions.
func (h *FileHandler) GetOptions() *FileHandlerOptions {
	return h.options
}

// ============================================================================
// Helpers
// ============================================================================

func boolToString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// trimsToEmpty reports whether s is blank: made only of characters up to
// and including the space.
func trimsToEmpty(s string) bool {
	return strings.TrimLeft(s, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f"+
		"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ") == ""
}

// isUnderUserHome reports whether a KiFS path is the user's home directory
// given by its alias, "~", or a path under it, "~/...".
func isUnderUserHome(path string) bool {
	return path == RemoteUserHomeDirPrefix ||
		strings.HasPrefix(path, RemoteUserHomeDirPrefix+KifsPathSeparator)
}

// isSameKifsPath reports whether reported, a path in the server's answer to
// a request for askedFor, is that path.
//
// The names are compared as given, but for the home directory: a path asked
// for as "~" or "~/..." is reported with the directory's full name, "~"
// followed by the user name ("~admin/a.txt" for "~/a.txt"). Everything after
// the home directory's name must then be the same, and the name reported
// must hold a user name.
func isSameKifsPath(askedFor, reported string) bool {
	if askedFor == reported {
		return true
	}
	if !isUnderUserHome(askedFor) || !strings.HasPrefix(reported, RemoteUserHomeDirPrefix) {
		return false
	}
	reportedHome, reportedRest := reported, ""
	if end := strings.Index(reported, KifsPathSeparator); end >= 0 {
		reportedHome, reportedRest = reported[:end], reported[end:]
	}
	return len(reportedHome) > len(RemoteUserHomeDirPrefix) &&
		strings.TrimPrefix(askedFor, RemoteUserHomeDirPrefix) == reportedRest
}

// listsKifsPath reports whether one of the paths the server reported, in
// answer to a request for askedFor, is that path. See isSameKifsPath.
func listsKifsPath(reported []string, askedFor string) bool {
	for _, path := range reported {
		if isSameKifsPath(askedFor, path) {
			return true
		}
	}
	return false
}

// copyOptions returns a copy of options, so that a request never shares the
// caller's map.
func copyOptions(options map[string]string) map[string]string {
	copied := make(map[string]string, len(options))
	for key, value := range options {
		copied[key] = value
	}
	return copied
}
