package kifs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"
)

// MergeBuffers merges multiple byte slices into a single buffer.
func MergeBuffers(buffers [][]byte) []byte {
	var totalLen int
	for _, b := range buffers {
		totalLen += len(b)
	}

	result := make([]byte, 0, totalLen)
	for _, b := range buffers {
		result = append(result, b...)
	}

	return result
}

// SplitBuffer splits a buffer into parts of the specified size.
func SplitBuffer(data []byte, partSize int64) [][]byte {
	var parts [][]byte
	dataLen := int64(len(data))

	for offset := int64(0); offset < dataLen; offset += partSize {
		end := offset + partSize
		if end > dataLen {
			end = dataLen
		}
		parts = append(parts, data[offset:end])
	}

	return parts
}

// ParseFilePath parses a file path into its components.
func ParseFilePath(path string) (root, baseDir, fileName string) {
	// Normalize path
	path = filepath.Clean(path)

	// Get the directory and file name
	dir := filepath.Dir(path)
	fileName = filepath.Base(path)

	// Determine root (drive letter on Windows, "/" on Unix)
	root = ""
	if len(path) > 0 {
		if path[0] == '/' {
			root = "/"
		} else if len(path) > 2 && path[1] == ':' {
			root = path[:2]
		}
	}

	// Base dir is the directory without the root
	baseDir = strings.TrimPrefix(dir, root)
	baseDir = strings.TrimPrefix(baseDir, "/")

	return root, baseDir, fileName
}

// NormalizeKifsPath normalizes a KiFS path to the form the server lists
// names in, and the handler builds them in: <directory>/<file>, with /
// between the parts and none at either end. Backslashes become slashes,
// repeated slashes one, and leading and trailing slashes are removed (the
// server ignores a leading one). A path starting with ~, the user's home
// directory, is kept as it is otherwise.
func NormalizeKifsPath(path string) string {
	path = strings.ReplaceAll(path, "\\", KifsPathSeparator)
	for strings.Contains(path, "//") {
		path = strings.ReplaceAll(path, "//", KifsPathSeparator)
	}
	return strings.Trim(path, KifsPathSeparator)
}

// JoinKifsPath joins KiFS path components with /, normalized as
// NormalizeKifsPath does.
func JoinKifsPath(base string, components ...string) string {
	parts := []string{base}
	parts = append(parts, components...)

	// Join with forward slashes
	result := strings.Join(parts, "/")

	return NormalizeKifsPath(result)
}

// IsGlobPattern reports whether a name to upload may be a glob pattern:
// whether it contains *, ?, [ or {, or a backslash where that is not the
// path separator. (A backslash escapes the next character of a pattern; on
// Windows it separates path components and makes no pattern.) An upload
// searches for such a name only when no file or directory has that very
// name.
func IsGlobPattern(s string) bool {
	return isGlobPattern(s)
}

// ExpandGlob returns the local files an upload of pattern, without recursion,
// finds, in the order found: those matching a glob pattern, with the glob
// syntax uploads use (*, **, ?, [...], [!...], {a,b}), their paths absolute;
// for a directory's name, the files directly in it, as <directory>/* finds
// them; or, for a file's name, the name as the upload joins it (./<name> for a
// bare name), if it exists. ** searches subdirectories, as it does in an
// upload. A name that exists is taken as it is written, as an upload takes
// it, and is a pattern only when nothing has that name.
//
// Where an upload refuses a name that resolves to no file, this gives no
// files. An invalid pattern fails with a kinetica.KindConfig error caused by
// a *GlobSyntaxError, and a directory that cannot be read with one caused by
// the error reading it, as the upload does.
func ExpandGlob(pattern string) ([]string, error) {
	locals, _, problems, err := findLocalFiles(zap.NewNop(), []string{pattern}, "", false)
	if err != nil {
		return nil, err
	}
	for _, problem := range problems {
		if problem.cause != nil {
			return nil, problem.cause
		}
	}
	return locals, nil
}

// FileExists reports whether a local file or directory exists: the check
// the upload makes of a name given, except that a name with a glob
// character is not taken to exist. A blank name does not.
func FileExists(path string) bool {
	if strings.TrimSpace(path) == "" || strings.ContainsAny(path, "*?{[") {
		return false
	}
	return localFileExists(path)
}

// DirExists checks if a local directory exists.
func DirExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// EnsureDir ensures a directory exists, creating it if necessary.
func EnsureDir(path string) error {
	return os.MkdirAll(path, 0755)
}

// GetFileSize returns the size of a file in bytes.
func GetFileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// ReadFileChunk reads length bytes of a file from offset: fewer only when the
// file ends first, and io.EOF when offset is at or past its end.
func ReadFileChunk(path string, offset, length int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	_, err = file.Seek(offset, io.SeekStart)
	if err != nil {
		return nil, err
	}

	data := make([]byte, length)
	n, err := io.ReadFull(file, data)
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, err
	}

	return data[:n], nil
}

// WriteFileChunk writes a chunk of data to a file at a specific offset.
func WriteFileChunk(path string, data []byte, offset int64) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		return err
	}
	defer file.Close()

	_, err = file.WriteAt(data, offset)
	return err
}

// FormatBytes formats a byte count as a human-readable string.
func FormatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// PrettyJSON formats a value as pretty-printed JSON.
func PrettyJSON(v interface{}) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return buf.String()
}

// StringSliceContains checks if a string slice contains a value.
func StringSliceContains(slice []string, value string) bool {
	for _, s := range slice {
		if s == value {
			return true
		}
	}
	return false
}

// UniqueStrings returns a slice with unique strings.
func UniqueStrings(input []string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, s := range input {
		if !seen[s] {
			seen[s] = true
			result = append(result, s)
		}
	}
	return result
}

// FilterStrings filters a string slice based on a predicate.
func FilterStrings(input []string, predicate func(string) bool) []string {
	var result []string
	for _, s := range input {
		if predicate(s) {
			result = append(result, s)
		}
	}
	return result
}

// MapStrings applies a function to each string in a slice.
func MapStrings(input []string, mapper func(string) string) []string {
	result := make([]string, len(input))
	for i, s := range input {
		result[i] = mapper(s)
	}
	return result
}
