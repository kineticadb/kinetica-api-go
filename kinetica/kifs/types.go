// Package kifs provides file handling capabilities for Kinetica's file system
// (KiFS).
//
// KiFS stores and manages files directly within Kinetica. This package
// provides:
//   - Uploading local files, named or matched by glob patterns (*, **, ?,
//     [...], [!...], {a,b})
//   - Downloading files, single files or whole directories
//   - Multi-part upload and download of files larger than the split size
//     (60 MB by default)
//   - Directory and file management (create, delete, list)
//   - Ingesting local files into tables
//
// # Example
//
//	handler := kifs.NewFileHandler(db)
//
//	// Create a directory and upload files into it
//	if err := handler.CreateDirectory(ctx, "my_dir", true); err != nil { ... }
//	results, err := handler.Upload(ctx, "/local/path/*.csv", "my_dir")
//
//	// Download a file into an existing local directory
//	results, err = handler.Download(ctx, "my_dir/file.csv", "/local/dir")
//
//	// Ingest local files into a table
//	ingestResult, err := handler.Ingest(ctx, []string{"/local/data/*.csv"}, "my_table", nil, nil)
package kifs

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// OpMode represents the operation mode (upload or download). It has no
// unset value; see Result.OpMode.
type OpMode int

const (
	// OpModeUpload indicates an upload operation.
	OpModeUpload OpMode = iota
	// OpModeDownload indicates a download operation.
	OpModeDownload
)

// String returns the string representation of OpMode.
func (m OpMode) String() string {
	switch m {
	case OpModeUpload:
		return "UPLOAD"
	case OpModeDownload:
		return "DOWNLOAD"
	default:
		return "UNKNOWN"
	}
}

// MultiPartOperation represents the stage of a multi-part upload.
type MultiPartOperation int

const (
	// MultiPartOpNone indicates no multi-part operation.
	MultiPartOpNone MultiPartOperation = iota
	// MultiPartOpInit initializes a multi-part upload.
	MultiPartOpInit
	// MultiPartOpUploadPart uploads a single part.
	MultiPartOpUploadPart
	// MultiPartOpComplete completes the multi-part upload.
	MultiPartOpComplete
	// MultiPartOpCancel cancels the multi-part upload.
	MultiPartOpCancel
)

// String returns the operation's value for the multipart_operation option.
func (o MultiPartOperation) String() string {
	switch o {
	case MultiPartOpInit:
		return "init"
	case MultiPartOpUploadPart:
		return "upload_part"
	case MultiPartOpComplete:
		return "complete"
	case MultiPartOpCancel:
		return "cancel"
	default:
		return "none"
	}
}

// constantName returns the operation's name as MultiPartUploadInfo.String
// prints it: INIT, UPLOAD_PART, COMPLETE, CANCEL or NONE.
func (o MultiPartOperation) constantName() string {
	switch o {
	case MultiPartOpInit:
		return "INIT"
	case MultiPartOpUploadPart:
		return "UPLOAD_PART"
	case MultiPartOpComplete:
		return "COMPLETE"
	case MultiPartOpCancel:
		return "CANCEL"
	default:
		return "NONE"
	}
}

// KifsFileInfo contains metadata about a file in KIFS.
type KifsFileInfo struct {
	// FileName is the full KIFS path of the file.
	FileName string
	// FileSize is the size of the file in bytes.
	FileSize int64
	// CreatedBy is the username of the creator.
	CreatedBy string
	// CreationTime is the timestamp when the file was created.
	CreationTime time.Time
	// Info contains additional metadata: the info of the /show/files
	// answer.
	Info map[string]string
}

// String describes the file in this form:
//
//	KifsFileInfo{fileSize=16, fileName='d/a.csv', createdBy='admin', creationTime=1760000000123, info={k=v}}
//
// with the creation time in milliseconds since the epoch (0 for the zero
// time) and Info written by mapText.
func (f *KifsFileInfo) String() string {
	return fmt.Sprintf("KifsFileInfo{fileSize=%d, fileName='%s', createdBy='%s', creationTime=%d, info=%s}",
		f.FileSize, f.FileName, f.CreatedBy, epochMillis(f.CreationTime), mapText(f.Info))
}

// KifsDirectoryInfo contains metadata about a directory in KIFS.
type KifsDirectoryInfo struct {
	// KifsPath is the full path of the directory.
	KifsPath string
	// CreatedBy is the username of the creator.
	CreatedBy string
	// CreationTime is the timestamp when the directory was created.
	CreationTime time.Time
	// Permission contains permission information.
	Permission string
	// Info contains additional metadata. The handler leaves it nil.
	Info map[string]string
}

// String describes the directory in this form:
//
//	KifsDirectoryInfo{kifsPath='d', createdBy='admin', creationTime=1760000000123, permission='directory_write', info=null}
//
// with the creation time in milliseconds since the epoch (0 for the zero
// time) and Info written by mapText.
func (d *KifsDirectoryInfo) String() string {
	return fmt.Sprintf("KifsDirectoryInfo{kifsPath='%s', createdBy='%s', creationTime=%d, permission='%s', info=%s}",
		d.KifsPath, d.CreatedBy, epochMillis(d.CreationTime), d.Permission, mapText(d.Info))
}

// epochMillis returns t in milliseconds since the epoch, and 0 for the zero
// time.
func epochMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// mapText writes a map as {key=value, key=value}, and a nil map as null. A
// Go map has no order, so the keys are written sorted, giving a stable text.
func mapText(m map[string]string) string {
	if m == nil {
		return "null"
	}
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(m[key])
	}
	b.WriteByte('}')
	return b.String()
}

// MultiPartUploadInfo describes one stage of a multi-part upload.
type MultiPartUploadInfo struct {
	// UUID is the unique identifier of the multi-part upload job.
	UUID string
	// PartOperation is the stage: init, upload_part, complete or cancel.
	PartOperation MultiPartOperation
	// UploadPartNumber is the number of the part uploaded, counting from 1;
	// 0 for the init, complete and cancel stages.
	UploadPartNumber int64
	// TotalParts is the number of parts of the upload; 0 for the init,
	// complete and cancel stages.
	TotalParts int64
	// FileName is the KiFS name of the file being uploaded.
	FileName string
}

// String describes the stage in this form:
//
//	MultiPartUploadInfo{uuid='<uuid>', partOperation=UPLOAD_PART, uploadPartNumber=1, totalParts=3, fileName='d/big.bin'}
//
// with the operation's name in upper case (INIT, UPLOAD_PART, COMPLETE,
// CANCEL or NONE), not the value MultiPartOperation.String gives, and
// 'null' for an empty UUID or file name.
// A nil MultiPartUploadInfo is null.
func (i *MultiPartUploadInfo) String() string {
	if i == nil {
		return "null"
	}
	return fmt.Sprintf("MultiPartUploadInfo{uuid='%s', partOperation=%s, uploadPartNumber=%d, totalParts=%d, fileName='%s'}",
		textOrNull(i.UUID), i.PartOperation.constantName(), i.UploadPartNumber, i.TotalParts, textOrNull(i.FileName))
}

// textOrNull returns s, or null for an empty s.
func textOrNull(s string) string {
	if s == "" {
		return "null"
	}
	return s
}

// MultiPartDownloadInfo describes one part of a multi-part download.
type MultiPartDownloadInfo struct {
	// FileName is the KiFS name of the file being downloaded.
	FileName string
	// ReadOffset is the starting byte position of this part.
	ReadOffset int64
	// ReadLength is the number of bytes asked for this part.
	ReadLength int64
	// DownloadPartNumber is the number of this part, counting from 0.
	DownloadPartNumber int64
	// TotalParts is the total number of parts in this download.
	TotalParts int64
}

// Result represents the outcome of a file operation.
//
// An upload gives one per multi-part file, named by its local path; one per
// batch of whole files sent, listing them in FullFileNames with FileName
// empty, whether the batch was uploaded or failed; and one per file that
// could not be read, named by its local path.
// A download gives one per file, named by its KiFS path.
type Result struct {
	// FileName is the file the result is for; empty for a batch of whole
	// files uploaded together.
	FileName string
	// FullFileNames lists the KiFS names of the files of a batch sent
	// together, uploaded or not as Successful says, and of a multi-part
	// upload's completing stage.
	FullFileNames []string
	// Successful indicates whether the operation succeeded.
	Successful bool
	// Error is the failure, if any. Its text is ErrorMessage; it unwraps to
	// the error that caused it, where there was one.
	Error error
	// ErrorMessage describes the failure.
	ErrorMessage string
	// OpMode indicates whether this was an upload or download. It is
	// OpModeUpload for a batch of whole files uploaded and for a file that
	// could not be read.
	OpMode OpMode
	// IsMultiPart indicates whether this was a multi-part operation.
	IsMultiPart bool
	// UploadInfo describes a multi-part upload stage.
	UploadInfo *MultiPartUploadInfo
	// DownloadInfo describes a multi-part download part.
	DownloadInfo *MultiPartDownloadInfo
	// BytesTransferred is the number of bytes sent or received for this
	// result; 0 for a failure or a downloaded file left as it was.
	BytesTransferred int64
}

// String describes the result in this form:
//
//	Result{fileName='d/big.bin', successful=true, error=null, errorMessage='null', opMode=UPLOAD, multiPart=true, uploadInfo=MultiPartUploadInfo{...}}
//
// with 'null' for an empty FileName or ErrorMessage, and null for a nil
// Error or UploadInfo. The error part is Error's own text.
// OpMode is always printed (see OpMode). FullFileNames, DownloadInfo and
// BytesTransferred are not printed.
// A nil Result is null.
func (r *Result) String() string {
	if r == nil {
		return "null"
	}
	errText := "null"
	if r.Error != nil {
		errText = r.Error.Error()
	}
	return fmt.Sprintf("Result{fileName='%s', successful=%t, error=%s, errorMessage='%s', opMode=%s, multiPart=%t, uploadInfo=%s}",
		textOrNull(r.FileName), r.Successful, errText, textOrNull(r.ErrorMessage), r.OpMode, r.IsMultiPart, r.UploadInfo)
}

// NewSuccessResult creates a new successful Result.
func NewSuccessResult(fileName string, opMode OpMode) *Result {
	return &Result{
		FileName:   fileName,
		Successful: true,
		OpMode:     opMode,
	}
}

// NewErrorResult creates a new error Result.
func NewErrorResult(fileName string, opMode OpMode, err error) *Result {
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	return &Result{
		FileName:     fileName,
		Successful:   false,
		Error:        err,
		ErrorMessage: errMsg,
		OpMode:       opMode,
	}
}

// NewMultiPartUploadResult creates a Result for a multi-part upload operation.
func NewMultiPartUploadResult(fileName string, uploadInfo *MultiPartUploadInfo, successful bool, err error) *Result {
	r := &Result{
		FileName:    fileName,
		Successful:  successful,
		IsMultiPart: true,
		UploadInfo:  uploadInfo,
		OpMode:      OpModeUpload,
	}
	if err != nil {
		r.Error = err
		r.ErrorMessage = err.Error()
	}
	return r
}

// NewMultiPartDownloadResult creates a Result for a multi-part download operation.
func NewMultiPartDownloadResult(fileName string, downloadInfo *MultiPartDownloadInfo, successful bool, err error) *Result {
	r := &Result{
		FileName:     fileName,
		Successful:   successful,
		IsMultiPart:  true,
		DownloadInfo: downloadInfo,
		OpMode:       OpModeDownload,
	}
	if err != nil {
		r.Error = err
		r.ErrorMessage = err.Error()
	}
	return r
}

// failureResult creates a failed Result whose message is message, keeping
// cause, if any, reachable from its Error.
func failureResult(fileName string, opMode OpMode, message string, cause error) *Result {
	return &Result{
		FileName:     fileName,
		Error:        &messageError{message: message, cause: cause},
		ErrorMessage: message,
		OpMode:       opMode,
	}
}

// messageError is a failure with a message of its own, such as a Result's
// Error, unwrapping to the error behind it.
type messageError struct {
	message string
	cause   error
}

func (e *messageError) Error() string { return e.message }

func (e *messageError) Unwrap() error { return e.cause }

// ============================================================================
// Error Aggregation Utilities
// ============================================================================

// AggregatedError holds every failure of a transfer, in the order the files
// were attempted. Uploads and downloads attempt every file and report the
// failures together, in one error with the messages joined a line each.
//
// The transfers return it as the cause of a kinetica.KindAPI error whose
// message is the same text, so errors.As finds it and errors.Is finds every
// error it holds.
type AggregatedError struct {
	Errors []error
}

// Error returns the failures' messages, a line each.
func (e *AggregatedError) Error() string {
	messages := make([]string, 0, len(e.Errors))
	for _, err := range e.Errors {
		if err != nil {
			messages = append(messages, err.Error())
		}
	}
	return strings.Join(messages, "\n")
}

// Unwrap returns every error held, for errors.Is and errors.As.
func (e *AggregatedError) Unwrap() []error {
	return e.Errors
}

// HasErrors returns true if there are any errors.
func (e *AggregatedError) HasErrors() bool {
	return len(e.Errors) > 0
}

// Add adds an error to the aggregated error.
func (e *AggregatedError) Add(err error) {
	if err != nil {
		e.Errors = append(e.Errors, err)
	}
}

// AddFromResult adds the failure of a Result, if it failed with a message.
func (e *AggregatedError) AddFromResult(r *Result) {
	if r == nil || r.Successful || r.ErrorMessage == "" {
		return
	}
	if r.Error != nil && r.Error.Error() == r.ErrorMessage {
		e.Errors = append(e.Errors, r.Error)
	} else {
		e.Errors = append(e.Errors, &messageError{message: r.ErrorMessage, cause: r.Error})
	}
}

// NewAggregatedError creates a new AggregatedError.
func NewAggregatedError() *AggregatedError {
	return &AggregatedError{Errors: make([]error, 0)}
}

// AggregateResults folds the failures among results into one error, or
// returns nil if none failed: the error the transfers return.
//
// It is a kinetica.KindAPI error whose message is the failed results'
// messages, in order, a line each; its cause is the *AggregatedError
// holding each failure. A failure without a message is left out.
func AggregateResults(results []*Result) error {
	aggErr := NewAggregatedError()
	for _, r := range results {
		aggErr.AddFromResult(r)
	}
	if !aggErr.HasErrors() {
		return nil
	}
	return &kinetica.Error{Kind: kinetica.KindAPI, Msg: aggErr.Error(), Cause: aggErr}
}

// CountSuccessful returns the count of successful results.
func CountSuccessful(results []*Result) int {
	count := 0
	for _, r := range results {
		if r != nil && r.Successful {
			count++
		}
	}
	return count
}

// CountFailed returns the count of failed results.
func CountFailed(results []*Result) int {
	count := 0
	for _, r := range results {
		if r != nil && !r.Successful {
			count++
		}
	}
	return count
}

// GetFailedResults returns only the failed results.
func GetFailedResults(results []*Result) []*Result {
	var failed []*Result
	for _, r := range results {
		if r != nil && !r.Successful {
			failed = append(failed, r)
		}
	}
	return failed
}

// GetSuccessfulResults returns only the successful results.
func GetSuccessfulResults(results []*Result) []*Result {
	var successful []*Result
	for _, r := range results {
		if r != nil && r.Successful {
			successful = append(successful, r)
		}
	}
	return successful
}
