package kifs

// FileUploadListener receives upload progress notifications.
//
// Every call is made from the goroutine that called the upload, never
// concurrently, in this order: for each multi-part file in turn, OnPartUpload
// for each data part, then OnMultiPartUploadComplete (or, when the upload
// was cancelled after a failure, OnMultiPartUploadCancel, if the listener
// implements MultiPartUploadCancelListener); then, for the whole files,
// OnFullFileUpload for each file that could not be read, as its batch is
// read, and for each batch sent, as its request finishes.
type FileUploadListener interface {
	// OnPartUpload is called when a data part of a multi-part upload has
	// been uploaded; not for the initiating or completing stages.
	OnPartUpload(result *Result)
	// OnMultiPartUploadComplete is called when a multi-part upload has been
	// completed, with a result for every stage of the job, in order: the
	// initiating stage, one per part, and the completing stage. Only the
	// completing stage names the uploaded file in FullFileNames.
	OnMultiPartUploadComplete(results []*Result)
	// OnFullFileUpload is called for each batch of whole files sent in one
	// request, as it finishes, and for each file that could not be read to
	// be sent. For a batch, FullFileNames lists its files and FileName is
	// empty; if the request failed, Successful is false, FullFileNames
	// still lists the files, none of which was uploaded, and ErrorMessage
	// names them and says why. For a file that could not be read, FileName
	// is its local name and ErrorMessage says why.
	OnFullFileUpload(result *Result)
}

// MultiPartUploadCancelListener is implemented by an upload listener that
// wants to hear of a multi-part upload cancelled after one of its stages
// failed. A listener takes this notification by implementing this
// interface; one that does not is not told.
type MultiPartUploadCancelListener interface {
	// OnMultiPartUploadCancel is called with a result for every stage that
	// completed before the failure, followed by the cancelling stage. It is
	// informational only: the failure is also reported in the upload's
	// error. It is not called when the cancel request itself fails.
	OnMultiPartUploadCancel(results []*Result)
}

// FileDownloadListener receives download progress notifications.
//
// Every call is made from the goroutine that called the download, never
// concurrently, in this order: for each multi-part file in turn,
// OnPartDownload for each part, then OnMultiPartDownloadComplete; then, for
// each batch of whole files in turn, OnFullFileDownload.
type FileDownloadListener interface {
	// OnPartDownload is called when a part of a multi-part download has
	// been saved.
	OnPartDownload(result *Result)
	// OnMultiPartDownloadComplete is called when every part of a multi-part
	// download has been saved, with a result for each part.
	OnMultiPartDownloadComplete(results []*Result)
	// OnFullFileDownload is called once per batch of whole files fetched in
	// one request, with the KiFS names of those saved, when at least one
	// was. A file that exists locally with overwriting off is not fetched,
	// and is not named.
	OnFullFileDownload(fileNames []string)
}

// UploadListenerFuncs is a FileUploadListener, and a
// MultiPartUploadCancelListener, made of functions; a nil function ignores
// its notification.
type UploadListenerFuncs struct {
	// MultiPartUploadComplete is called for OnMultiPartUploadComplete.
	MultiPartUploadComplete func(results []*Result)
	// MultiPartUploadCancel is called for OnMultiPartUploadCancel.
	MultiPartUploadCancel func(results []*Result)
	// PartUpload is called for OnPartUpload.
	PartUpload func(result *Result)
	// FullFileUpload is called for OnFullFileUpload.
	FullFileUpload func(result *Result)
}

// OnPartUpload calls l.PartUpload, if set.
func (l *UploadListenerFuncs) OnPartUpload(result *Result) {
	if l.PartUpload != nil {
		l.PartUpload(result)
	}
}

// OnMultiPartUploadComplete calls l.MultiPartUploadComplete, if set.
func (l *UploadListenerFuncs) OnMultiPartUploadComplete(results []*Result) {
	if l.MultiPartUploadComplete != nil {
		l.MultiPartUploadComplete(results)
	}
}

// OnMultiPartUploadCancel calls l.MultiPartUploadCancel, if set.
func (l *UploadListenerFuncs) OnMultiPartUploadCancel(results []*Result) {
	if l.MultiPartUploadCancel != nil {
		l.MultiPartUploadCancel(results)
	}
}

// OnFullFileUpload calls l.FullFileUpload, if set.
func (l *UploadListenerFuncs) OnFullFileUpload(result *Result) {
	if l.FullFileUpload != nil {
		l.FullFileUpload(result)
	}
}

// DownloadListenerFuncs is a FileDownloadListener made of functions; a nil
// function ignores its notification.
type DownloadListenerFuncs struct {
	// MultiPartDownloadComplete is called for OnMultiPartDownloadComplete.
	MultiPartDownloadComplete func(results []*Result)
	// PartDownload is called for OnPartDownload.
	PartDownload func(result *Result)
	// FullFileDownload is called for OnFullFileDownload.
	FullFileDownload func(fileNames []string)
}

// OnPartDownload calls l.PartDownload, if set.
func (l *DownloadListenerFuncs) OnPartDownload(result *Result) {
	if l.PartDownload != nil {
		l.PartDownload(result)
	}
}

// OnMultiPartDownloadComplete calls l.MultiPartDownloadComplete, if set.
func (l *DownloadListenerFuncs) OnMultiPartDownloadComplete(results []*Result) {
	if l.MultiPartDownloadComplete != nil {
		l.MultiPartDownloadComplete(results)
	}
}

// OnFullFileDownload calls l.FullFileDownload, if set.
func (l *DownloadListenerFuncs) OnFullFileDownload(fileNames []string) {
	if l.FullFileDownload != nil {
		l.FullFileDownload(fileNames)
	}
}

// NoOpUploadListener is a FileUploadListener that does nothing. Passing it
// behaves exactly like passing nil.
type NoOpUploadListener struct{}

// OnPartUpload does nothing.
func (n *NoOpUploadListener) OnPartUpload(result *Result) {}

// OnMultiPartUploadComplete does nothing.
func (n *NoOpUploadListener) OnMultiPartUploadComplete(results []*Result) {}

// OnMultiPartUploadCancel does nothing.
func (n *NoOpUploadListener) OnMultiPartUploadCancel(results []*Result) {}

// OnFullFileUpload does nothing.
func (n *NoOpUploadListener) OnFullFileUpload(result *Result) {}

// NoOpDownloadListener is a FileDownloadListener that does nothing. Passing
// it behaves exactly like passing nil.
type NoOpDownloadListener struct{}

// OnPartDownload does nothing.
func (n *NoOpDownloadListener) OnPartDownload(result *Result) {}

// OnMultiPartDownloadComplete does nothing.
func (n *NoOpDownloadListener) OnMultiPartDownloadComplete(results []*Result) {}

// OnFullFileDownload does nothing.
func (n *NoOpDownloadListener) OnFullFileDownload(fileNames []string) {}
