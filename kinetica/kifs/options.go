package kifs

import (
	"fmt"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// ============================================================================
// KIFS Path Constants
// ============================================================================

// KifsPathSeparator is the separator between directory and file names in KIFS.
const KifsPathSeparator = "/"

// KifsPathPrefix is the prefix for KIFS file references used in ingestion.
const KifsPathPrefix = "kifs://"

// RemoteUserHomeDirPrefix is the alias for user's home directory in KIFS.
const RemoteUserHomeDirPrefix = "~"

// ============================================================================
// Default Configuration Constants
// ============================================================================

// DefaultFileSizeToSplit is the default threshold (60 MB) for multi-part
// transfers, and the largest one allowed. Files larger than this are
// transferred in parts; smaller ones are sent in batches of up to this size.
const DefaultFileSizeToSplit int64 = 60 * 1024 * 1024

// DefaultThreadPoolSize is the default number of full-file upload batches
// sent to the server concurrently.
const DefaultThreadPoolSize = 5

// DefaultThreadPoolTerminationTimeout is the default thread pool termination
// timeout, in seconds. It has no effect; see
// FileHandlerOptions.ThreadPoolTerminationTimeout.
const DefaultThreadPoolTerminationTimeout = 90

// DefaultMaxUploadBytesInFlight is the default ceiling on the full-file upload
// payload bytes held in memory at once, 128 MB.
//
// The default is a fixed size, as a Go process has no configured heap ceiling
// to derive it from.
const DefaultMaxUploadBytesInFlight int64 = 128 * 1024 * 1024

// DefaultTTL is the default time-to-live of uploaded files (-1 means no
// expiry).
const DefaultTTL int64 = -1

// ============================================================================
// FileHandlerOptions - Options for FileHandler
// ============================================================================

// FileHandlerOptions configures the file handler: the multi-part threshold
// and how many full-file upload batches are sent at once.
//
// The values are checked when a transfer starts (see Validate), so a size of
// 0, which the multi-part arithmetic divides by, or a pool of 0 fails the
// transfer rather than the process.
//
// The setters, which return the options for chaining and so no error, store
// any value. An invalid value then fails the next upload or download started
// with the options; the other calls of a handler do not use the options, and
// do not check them.
type FileHandlerOptions struct {
	// FileSizeToSplit is the threshold in bytes for transferring a file in
	// parts. Larger files are uploaded and downloaded in parts of this size;
	// smaller ones are sent in batches of up to this size.
	// Must be between 1 and 62,914,560 (60 MB). Default: 60 MB.
	FileSizeToSplit int64

	// ThreadPoolSize is the number of full-file upload batches sent to the
	// server concurrently. Uploads proceed in waves: up to this many batches
	// are sent at once, and the next wave starts when every batch of the
	// current one has finished.
	// Must be positive. The requests wait on the network rather than
	// compute, so the size is not limited by the number of processors.
	// Default: 5.
	ThreadPoolSize int

	// MaxUploadBytesInFlight is the ceiling on the full-file upload payload
	// bytes held in memory at once, across the batches being sent
	// concurrently. A wave is also closed once its batches reach it. Lower
	// it where memory is tight. Must be positive. Default: 128 MB.
	MaxUploadBytesInFlight int64

	// ThreadPoolTerminationTimeout is the thread pool termination timeout,
	// in seconds. It has no effect: there are no pools to shut down here, as
	// every request is waited for. Default: 90.
	ThreadPoolTerminationTimeout int
}

// NewDefaultFileHandlerOptions creates FileHandlerOptions with default values.
func NewDefaultFileHandlerOptions() *FileHandlerOptions {
	return &FileHandlerOptions{
		FileSizeToSplit:              DefaultFileSizeToSplit,
		ThreadPoolSize:               DefaultThreadPoolSize,
		MaxUploadBytesInFlight:       DefaultMaxUploadBytesInFlight,
		ThreadPoolTerminationTimeout: DefaultThreadPoolTerminationTimeout,
	}
}

// SetFileSizeToSplit sets the threshold for multi-part transfers. The value
// is checked when a transfer starts; see FileHandlerOptions.
func (o *FileHandlerOptions) SetFileSizeToSplit(size int64) *FileHandlerOptions {
	o.FileSizeToSplit = size
	return o
}

// SetThreadPoolSize sets the number of full-file upload batches sent
// concurrently. The value is checked when a transfer starts; see
// FileHandlerOptions.
func (o *FileHandlerOptions) SetThreadPoolSize(size int) *FileHandlerOptions {
	o.ThreadPoolSize = size
	return o
}

// SetMaxUploadBytesInFlight sets the ceiling on full-file upload payload
// bytes held in memory at once. The value is checked when a transfer starts;
// see FileHandlerOptions.
func (o *FileHandlerOptions) SetMaxUploadBytesInFlight(bytes int64) *FileHandlerOptions {
	o.MaxUploadBytesInFlight = bytes
	return o
}

// SetThreadPoolTerminationTimeout sets the thread pool termination timeout,
// in seconds. It has no effect; see ThreadPoolTerminationTimeout.
func (o *FileHandlerOptions) SetThreadPoolTerminationTimeout(seconds int) *FileHandlerOptions {
	o.ThreadPoolTerminationTimeout = seconds
	return o
}

// Validate checks the options, returning a kinetica.KindConfig error for the
// first invalid value: a FileSizeToSplit outside 1..62914560, or a
// ThreadPoolSize or MaxUploadBytesInFlight that is not positive.
func (o *FileHandlerOptions) Validate() error {
	if o.FileSizeToSplit <= 0 || o.FileSizeToSplit > DefaultFileSizeToSplit {
		return kinetica.NewError(kinetica.KindConfig, fmt.Sprintf(
			"FileSizeToSplit : Value must be a positive value less than or equal to %d", DefaultFileSizeToSplit))
	}
	if o.ThreadPoolSize <= 0 {
		return kinetica.NewError(kinetica.KindConfig, fmt.Sprintf(
			"Thread pool size must be a positive number; got %d", o.ThreadPoolSize))
	}
	if o.MaxUploadBytesInFlight <= 0 {
		return kinetica.NewError(kinetica.KindConfig, fmt.Sprintf(
			"MaxUploadBytesInFlight : Value must be a positive value; got %d", o.MaxUploadBytesInFlight))
	}
	return nil
}

// ============================================================================
// UploadOptions - Options for file upload operations
// ============================================================================

// UploadOptions configures file upload behavior.
type UploadOptions struct {
	// Recursive searches subdirectories for the files to upload.
	// Default: true
	//
	// This applies to glob patterns, and to a directory given by name, which
	// uploads its files as <directory>/* does. Files found below a pattern's
	// or a directory's own level go to the same path below the remote
	// directory. A file given by name is uploaded alone either way:
	// Upload("/data/file.csv") uploads that file, not also
	// /data/sub/file.csv.
	Recursive bool

	// TTL is the time-to-live in seconds for uploaded files. -1 or 0 means
	// no expiry; the ttl option is sent only for a positive value.
	// Default: -1
	TTL int64
}

// NewDefaultUploadOptions creates UploadOptions with default values:
// searching subdirectories, with no TTL.
func NewDefaultUploadOptions() *UploadOptions {
	return &UploadOptions{
		Recursive: true,
		TTL:       DefaultTTL,
	}
}

// SetRecursive sets whether patterns and directories given by name are
// searched below their own level. See UploadOptions.Recursive.
func (o *UploadOptions) SetRecursive(recursive bool) *UploadOptions {
	o.Recursive = recursive
	return o
}

// SetTTL sets the time-to-live for uploaded files.
func (o *UploadOptions) SetTTL(ttl int64) *UploadOptions {
	o.TTL = ttl
	return o
}

// ============================================================================
// DownloadOptions - Options for file download operations
// ============================================================================

// DownloadOptions configures file download behavior.
//
// The default options, which a download given none uses, overwrite existing
// files, but options made with NewDownloadOptions (or the zero value) do not
// until told to.
type DownloadOptions struct {
	// OverwriteExisting controls whether to overwrite existing local files.
	// A file that exists and is not to be overwritten is left as it is and
	// not fetched: a warning is logged, the download gives no result for
	// it, and its listener does not hear of it.
	OverwriteExisting bool
}

// NewDefaultDownloadOptions creates the default DownloadOptions, which
// overwrite existing files.
func NewDefaultDownloadOptions() *DownloadOptions {
	return &DownloadOptions{
		OverwriteExisting: true,
	}
}

// NewDownloadOptions creates DownloadOptions that do not overwrite existing
// files.
func NewDownloadOptions() *DownloadOptions {
	return &DownloadOptions{}
}

// SetOverwriteExisting sets whether to overwrite existing local files.
func (o *DownloadOptions) SetOverwriteExisting(overwrite bool) *DownloadOptions {
	o.OverwriteExisting = overwrite
	return o
}
