package kifs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
	"go.uber.org/zap"
)

// loggerOf returns the client's logger, or one that discards everything
// when there is no client.
func loggerOf(db *kinetica.Kinetica) *zap.Logger {
	if db == nil {
		return zap.NewNop()
	}
	return db.Logger()
}

// detachedIfDone returns ctx, or, once ctx has been cancelled or has expired,
// a context with its values but not its cancellation: for the requests that
// clean up after a failed transfer (a multi-part upload's cancel, the
// deletion of an ingest's staged files), which are worth attempting even
// then.
func detachedIfDone(ctx context.Context) context.Context {
	if ctx.Err() != nil {
		return context.WithoutCancel(ctx)
	}
	return ctx
}

// ============================================================================
// Full-file batches
// ============================================================================

// localRemote is a local file and the KiFS name it is uploaded to.
type localRemote struct {
	local  string
	remote string
}

// fileBatch is a batch of whole files uploaded in one request, in the order
// they were found.
type fileBatch struct {
	files     []localRemote
	totalSize int64
}

// batchFile is a file added to a fullFileBatcher.
type batchFile struct {
	localRemote
	size int64
}

// fullFileBatcher splits the files uploaded whole into batches. Files are
// kept in the order added, keyed by local path, and split into batches only
// when createBatches is called.
type fullFileBatcher struct {
	files        []batchFile
	index        map[string]int
	batches      []fileBatch
	maxBatchSize int64
}

func newFullFileBatcher(maxBatchSize int64) *fullFileBatcher {
	return &fullFileBatcher{index: make(map[string]int), maxBatchSize: maxBatchSize}
}

// add adds a file to be batched. Files are kept in insertion order keyed by
// local path, so a local file added again (say, because two patterns matched
// it) is not uploaded twice: it keeps its position and takes the latest
// remote name and size.
func (m *fullFileBatcher) add(local, remote string, size int64) {
	if i, ok := m.index[local]; ok {
		m.files[i].remote = remote
		m.files[i].size = size
		return
	}
	m.index[local] = len(m.files)
	m.files = append(m.files, batchFile{localRemote{local, remote}, size})
}

// createBatches splits the files added into batches. Files are taken in
// order and added to the current batch; a file that would take the batch
// past the size limit starts the next one instead, and a batch that reaches
// the limit exactly is closed. A file larger than the limit, which
// categorizeFilesBySize never adds, goes in a batch of its own rather than
// looping forever.
func (m *fullFileBatcher) createBatches() {
	m.batches = nil

	var sum int64
	var bucket fileBatch
	for i := 0; i < len(m.files); {
		f := m.files[i]
		advance := true

		if sum+f.size > m.maxBatchSize && len(bucket.files) > 0 {
			// This file overshoots the limit: close the bucket and take the
			// file again for the next one.
			advance = false
			sum = m.maxBatchSize
		} else {
			bucket.files = append(bucket.files, f.localRemote)
			bucket.totalSize += f.size
			sum += f.size
		}

		if sum >= m.maxBatchSize {
			m.batches = append(m.batches, bucket)
			bucket = fileBatch{}
			sum = 0
		}

		if advance {
			i++
		}
	}

	if len(bucket.files) > 0 {
		m.batches = append(m.batches, bucket)
	}
}

// clear forgets every file and batch.
func (m *fullFileBatcher) clear() {
	m.files = nil
	m.index = make(map[string]int)
	m.batches = nil
}

// ============================================================================
// Local files
// ============================================================================

// isGlobPattern reports whether s contains a glob character: *, ?, { or [,
// or a backslash where that is not the path separator. See hasGlobCharacter.
func isGlobPattern(s string) bool {
	return hasGlobCharacter(s, filepath.Separator)
}

// hasGlobCharacter reports whether s contains a glob character on a
// platform whose path separator is separator.
//
// A backslash escapes the next character of a pattern, so a name with one
// is a pattern; but not where the backslash separates path components, or
// every path written with it would be one.
func hasGlobCharacter(s string, separator rune) bool {
	if strings.ContainsAny(s, "*?{[") {
		return true
	}
	return separator != '\\' && strings.ContainsRune(s, '\\')
}

// localPathExists reports whether a file or directory of exactly this name
// exists, whatever characters the name holds.
func localPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// localDirExists reports whether path is an existing local directory; a
// blank name is not.
func localDirExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// localFileExists reports whether path exists locally, as a file or a
// directory. A blank name does not; one
// containing *, ?, { or [ may be a pattern and is taken to exist, for the
// resolution to decide: it refuses a pattern that matches nothing. A
// backslash alone does not make a pattern here.
func localFileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	if strings.ContainsAny(path, "*?{[") {
		return true
	}
	_, err := os.Stat(path)
	return err == nil
}

// isPathSeparator reports whether c separates path components here.
func isPathSeparator(c byte) bool {
	return c == '/' || (runtime.GOOS == "windows" && c == '\\')
}

// pathComponents splits a path into its root (volume and separator, if any)
// and its other components: repeated separators and a trailing one
// ignored, and "." dropped except at the start of a relative path.
func pathComponents(path string) (root string, parts []string) {
	volume := filepath.VolumeName(path)
	rest := path[len(volume):]
	root = volume
	if rest != "" && isPathSeparator(rest[0]) {
		root += string(filepath.Separator)
	}
	fields := strings.FieldsFunc(rest, func(r rune) bool {
		return r < utf8.RuneSelf && isPathSeparator(byte(r))
	})
	for _, part := range fields {
		if part == "." && (root != "" || len(parts) > 0) {
			continue
		}
		parts = append(parts, part)
	}
	return root, parts
}

// joinComponents joins a root and path components back into a path, "."
// when there is nothing to join.
func joinComponents(root string, parts []string) string {
	path := root + strings.Join(parts, string(filepath.Separator))
	if path == "" {
		return "."
	}
	return path
}

// parseFileName splits a name to upload into the directory to search and
// the pattern to search it for.
//
// For a glob pattern, the directory is everything before the first path
// component containing a glob character (so it never contains one itself),
// and the pattern is that component and those after it. For any other name,
// the directory is its parent and the pattern its file name. The directory
// is "." when there is none.
func parseFileName(raw string) (baseDir, pattern string) {
	root, parts := pathComponents(raw)

	if isGlobPattern(raw) {
		first := len(parts)
		for i, part := range parts {
			if isGlobPattern(part) {
				first = i
				break
			}
		}
		return joinComponents(root, parts[:first]), strings.Join(parts[first:], string(filepath.Separator))
	}

	if len(parts) == 0 || parts[len(parts)-1] == ".." || parts[len(parts)-1] == "." {
		// No file name: the path ends in ".." or "." or has no components
		return ".", ""
	}
	return joinComponents(root, parts[:len(parts)-1]), parts[len(parts)-1]
}

// normalizeAbsolute makes a path absolute, without touching the file
// system: its "." components and each "x/.." are removed first, which keeps
// the leading ".." of a relative path, and a relative result is then put
// after the working directory as it is. So from /w/cwd, ../data is
// /w/cwd/../data, and that is the text local paths found below it keep, in
// results and messages.
func normalizeAbsolute(path string) (string, error) {
	if path == "" {
		return "", errors.New("cannot make an empty path absolute")
	}
	clean := filepath.Clean(path)
	if filepath.IsAbs(clean) {
		return clean, nil
	}
	if filepath.VolumeName(clean) != "" || os.IsPathSeparator(clean[0]) {
		// Rooted or on a drive, but not absolute (Windows): the system's
		// rules apply
		return filepath.Abs(clean)
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if clean == "." {
		return wd, nil
	}
	return resolvePath(wd, clean), nil
}

// resolvePath joins dir and name with a separator, without cleaning the
// result as filepath.Join does.
func resolvePath(dir, name string) string {
	if dir != "" && os.IsPathSeparator(dir[len(dir)-1]) {
		return dir + name
	}
	return dir + string(filepath.Separator) + name
}

// walkFiles appends the non-directory entries under dir to out, depth
// first, each directory's entries before the next sibling, at most maxDepth
// levels down. depth is the depth of dir's entries.
//
// Symbolic links to directories are not followed, and a link to a directory
// is not reported, while a link to a file (or a dangling link) is. Each
// directory's entries are taken sorted by name, so the upload order, and the
// batches built from it, do not vary from run to run.
func walkFiles(dir string, depth, maxDepth int, out *[]string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// The error's own text, such as "open <dir>: permission denied"
		return &kinetica.Error{Kind: kinetica.KindConfig, Msg: err.Error(), Cause: err}
	}

	for _, entry := range entries {
		// Joined without cleaning, keeping dir's text
		path := resolvePath(dir, entry.Name())

		info, statErr := os.Stat(path)
		if statErr != nil || !info.IsDir() {
			*out = append(*out, path)
		}

		// A DirEntry's type does not follow links, so a link to a directory
		// is not descended into.
		if entry.IsDir() && depth < maxDepth {
			if err := walkFiles(path, depth+1, maxDepth, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// searchLocalDirectories finds the local files under baseDir that pattern
// matches, and the KiFS name of each under targetDir.
//
//   - The search starts at baseDir, made absolute and normalized; one that
//     is not a directory is logged and yields no files.
//   - A pattern with no path separator is matched against each file's name;
//     one with a separator against the file's absolute path, as
//     <baseDir>/<pattern>.
//   - The search descends into subdirectories when recursive is set or the
//     pattern contains **, and otherwise looks only at baseDir's own
//     entries. So with recursive, sub/*.csv still matches only
//     <baseDir>/sub/*.csv, and without it, */x.csv matches nothing.
//   - Patterns use the glob syntax globToRegexp describes.
//   - KiFS names mirror the directory structure below baseDir; local paths
//     are absolute, with baseDir's text as normalizeAbsolute gives it (so
//     ../data/a.csv, from /w/cwd, is /w/cwd/../data/a.csv). A pattern with
//     a separator still matches below such a directory.
//
// An invalid pattern gives a kinetica.KindConfig error caused by a
// *GlobSyntaxError, with its message; a directory that cannot be listed,
// the start directory or one below it, gives one caused by the error
// listing it, with that error's text, such as "open <dir>: permission
// denied".
func searchLocalDirectories(log *zap.Logger, baseDir, pattern, targetDir string, recursive bool) (locals, remotes []string, err error) {
	start, err := normalizeAbsolute(baseDir)
	if err != nil {
		return nil, nil, kinetica.NewError(kinetica.KindConfig,
			fmt.Sprintf("Failed to resolve directory '%s': %v", baseDir, err))
	}
	if info, statErr := os.Stat(start); statErr != nil || !info.IsDir() {
		// A missing directory is logged and yields no files; the caller
		// decides what finding none means.
		log.Error("Directory does not exist: " + baseDir)
		return nil, nil, nil
	}

	// Match the full path, or just the file name, depending on the pattern.
	// A full path is matched with the start directory and the path both
	// cleaned of a leading "..", so that a pattern still matches below such
	// a directory.
	matchFullPath := strings.ContainsRune(pattern, filepath.Separator) || strings.Contains(pattern, "/")
	globPattern := pattern
	if matchFullPath {
		globPattern = filepath.Clean(start) + string(filepath.Separator) + pattern
		// On Windows the path's backslashes would read as glob escapes, so
		// they are doubled.
		if runtime.GOOS == "windows" {
			globPattern = strings.ReplaceAll(globPattern, `\`, `\\`)
		}
	}

	log.Debug(fmt.Sprintf("Searching %s with pattern: %s", start, globPattern))

	matcher, err := compileGlob(globPattern)
	if err != nil {
		// Its message, and the *GlobSyntaxError as the cause
		return nil, nil, &kinetica.Error{Kind: kinetica.KindConfig, Msg: err.Error(), Cause: err}
	}

	maxDepth := 1
	if recursive || strings.Contains(pattern, "**") {
		maxDepth = math.MaxInt
	}

	var found []string
	if err := walkFiles(start, 1, maxDepth, &found); err != nil {
		return nil, nil, err
	}

	for _, path := range found {
		subject := filepath.Base(path)
		if matchFullPath {
			subject = filepath.Clean(path)
		}
		if !matcher.MatchString(subject) {
			continue
		}

		// The KiFS name: the target directory and the file's path below the
		// start directory
		relative, relErr := filepath.Rel(start, path)
		if relErr != nil {
			relative = filepath.Base(path)
		}
		remote := filepath.ToSlash(relative)
		if targetDir != "" {
			remote = targetDir + KifsPathSeparator + remote
		}

		locals = append(locals, path)
		remotes = append(remotes, remote)
	}

	log.Debug(fmt.Sprintf("Found %d files matching pattern", len(locals)))
	return locals, remotes, nil
}

// categorizeFilesBySize sorts the files resolved into full-file batches and
// multi-part files by size. A file whose size cannot be read (say, because
// it was deleted after the search found it) is logged and left out, rather
// than failing the whole upload.
func categorizeFilesBySize(log *zap.Logger, locals, remotes []string, split int64) (*fullFileBatcher, []localRemote) {
	manager := newFullFileBatcher(split)
	var multiPart []localRemote

	for i, local := range locals {
		info, err := os.Stat(local)
		if err != nil {
			log.Error(fmt.Sprintf("Error getting attributes for file <%s>: %s", local, ioFailureMessage(local, err)))
			continue
		}
		size := info.Size()
		if size > split {
			multiPart = append(multiPart, localRemote{local, remotes[i]})
		} else {
			manager.add(local, remotes[i], size)
		}
	}

	manager.createBatches()
	return manager, multiPart
}

// kifsFileName returns the text after the last separator of a KiFS path, or
// "" if it has none.
//
// Saving each downloaded file under this name directly in the local
// directory would flatten the KiFS directory structure; downloads keep it
// (see downloadRelativePath).
func kifsFileName(kifsPath string) string {
	if i := strings.LastIndex(kifsPath, KifsPathSeparator); i >= 0 {
		return kifsPath[i+1:]
	}
	return ""
}

// downloadRelativePath returns where below the local directory a downloaded
// KiFS file goes: its path relative to the KiFS path it was asked for by,
// "/"-separated.
//
// Downloading the directory dir saves dir/a.csv as a.csv and dir/sub/x.csv
// as sub/x.csv, so that two files of one name in different subdirectories
// do not collide. A file asked for by its own name, or by a pattern, goes
// relative to the directory holding the name asked for, and a file under none
// of these under its own name.
//
// It fails, with the message the file's result then carries, for a name
// with a ".." component, which could leave the local directory, or one
// that is not a local name at all.
func downloadRelativePath(requested, kifsName string) (string, error) {
	requested = strings.TrimRight(requested, KifsPathSeparator)
	below := func(base string) (string, bool) {
		rest, ok := strings.CutPrefix(kifsName, base+KifsPathSeparator)
		return rest, ok && rest != ""
	}

	relative, ok := "", false
	if kifsName != requested {
		relative, ok = below(requested)
	}
	if i := strings.LastIndex(requested, KifsPathSeparator); !ok && i >= 0 {
		relative, ok = below(requested[:i])
	}
	if !ok {
		relative = kifsName[strings.LastIndex(kifsName, KifsPathSeparator)+1:]
	}

	outside := fmt.Errorf("KiFS file <%s> would be saved outside the local directory", kifsName)
	var parts []string
	for _, part := range strings.Split(relative, KifsPathSeparator) {
		switch part {
		case "", ".":
		case "..":
			return "", outside
		default:
			parts = append(parts, part)
		}
	}
	relative = strings.Join(parts, KifsPathSeparator)
	// Also refuses, on Windows, a name a backslash or a drive takes elsewhere
	if !filepath.IsLocal(filepath.FromSlash(relative)) {
		return "", outside
	}
	return relative, nil
}

// parentOf returns the directory path is in, keeping path's text, where
// filepath.Dir would clean it.
func parentOf(path string) string {
	i := strings.LastIndexFunc(path, func(r rune) bool { return r < utf8.RuneSelf && isPathSeparator(byte(r)) })
	switch {
	case i < 0:
		return "."
	case i <= len(filepath.VolumeName(path)):
		// The root
		return path[:i+1]
	default:
		return path[:i]
	}
}

// ioFailureMessage returns the message for err on path, a system error:
//
//   - a missing file, a refused access (EACCES, not EPERM) or a file in the
//     way names just the path;
//   - any other failure to open, look up or delete a file names the path
//     and the system's reason: "<path>: Is a directory", with " or unable
//     to access attributes of symbolic link" after a symbolic link loop's
//     reason;
//   - a failure to read, write or close a file already open gives the
//     reason alone.
//
// The reason is the system's, as Go words it with its first letter in
// upper case: glibc's strerror text, on Linux.
func ioFailureMessage(path string, err error) string {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) ||
		(errors.Is(err, fs.ErrPermission) && !errors.Is(err, syscall.EPERM)) {
		return path
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		return err.Error()
	}
	reason := capitalized(pathErr.Err.Error())
	switch pathErr.Op {
	case "read", "write", "close", "seek", "readat", "writeat", "sync":
		return reason
	}
	if errors.Is(err, syscall.ELOOP) {
		reason += " or unable to access attributes of symbolic link"
	}
	return path + ": " + reason
}

// capitalized returns s with its first letter in upper case.
func capitalized(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

// ============================================================================
// Batched error reporting
// ============================================================================

// aggregateFailures folds the results of a transfer into one error, or nil
// if every file succeeded: the failures' messages, in order, a line each.
// See AggregateResults.
func aggregateFailures(results []*Result) error {
	return AggregateResults(results)
}
