package kifs

import (
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// The characters the glob translation escapes when they stand for
// themselves.
const (
	globRegexMeta = ".^$+{[]|()"
	globGlobMeta  = "\\*?[{"
)

// GlobSyntaxError is a glob pattern that is not valid, as an upload rejects
// it. Its fields are what is wrong, the pattern and the position, and Error
// gives the message the JDK gives (as of JDK 21):
//
//	Missing '} near index 4
//	{a,x1
//	    ^
//
// Most errors are found in the glob, which is then the pattern. An empty
// class ([] or [!]) gets through the JDK's translation of the glob into a
// regular expression and fails the compilation of the expression, which is
// then the pattern, as the JDK writes it.
//
// The upload returns it as the cause of a kinetica.KindConfig error with the
// same message.
type GlobSyntaxError struct {
	// Description is what is wrong, such as "Missing '}" (the closing quote
	// is left out).
	Description string
	// Pattern is the glob, or the regular expression the JDK translates it
	// to, in which the error is.
	Pattern string
	// Index is the position of the error in Pattern: in UTF-16 code units in
	// a glob, and in code points in a regular expression.
	Index int
}

// Error returns the message for the pattern: the description and
// index, the pattern, and a caret under the error unless the index is at the
// pattern's end, a line each, with the platform's line separator.
func (e *GlobSyntaxError) Error() string {
	newline := "\n"
	if runtime.GOOS == "windows" {
		newline = "\r\n"
	}
	var b strings.Builder
	b.WriteString(e.Description)
	if e.Index >= 0 {
		b.WriteString(" near index ")
		b.WriteString(strconv.Itoa(e.Index))
	}
	b.WriteString(newline)
	b.WriteString(e.Pattern)
	units := utf16.Encode([]rune(e.Pattern))
	if e.Index >= 0 && e.Index < len(units) {
		b.WriteString(newline)
		// The caret line keeps the pattern's tabs, as the JDK's does
		for _, unit := range units[:e.Index] {
			if unit == '\t' {
				b.WriteByte('\t')
			} else {
				b.WriteByte(' ')
			}
		}
		b.WriteByte('^')
	}
	return b.String()
}

// globToRegexp translates a glob pattern into a regular expression with
// the semantics of the JDK's glob. It follows the JDK's translation of a
// glob into a regular expression step by step:
//
//   - * matches within one path component and ** across components, so
//     base/**/*.csv needs at least one directory below base;
//   - ? matches one character other than the separator;
//   - [...] is a class ([!...] negated) that never matches the separator;
//   - {a,b} is a group of alternatives, which may not nest;
//   - a backslash escapes the next character.
//
// dos selects Windows' \ separator, as the JDK does per platform.
//
// An invalid pattern fails with the *GlobSyntaxError the JDK throws for
// it. Besides its own checks, the JDK's translation leaves the class of the
// expression it writes unclosed for an empty class, and for a range ending
// in a backslash just before the class's ], which the backslash then
// escapes; its regular expression compiler then fails with "Unclosed
// character class" at the expression's end, which is reported as such. The
// expression the JDK writes can be invalid in rarer ways, which are not
// reproduced: an empty class followed by a reversed range, such as []b-a,
// which the JDK reports as an "Illegal character range"; and a range ending
// in a backslash or [ followed by more of the class, which the JDK reads as
// an escape or a nested class.
//
// The JDK writes a class as the intersection [[^/]&&[...]], which Go's RE2
// syntax lacks; the class is written here without the separator instead:
// added to the excluded characters of a negated class, and cut out of any
// range of a positive class that spans it (a positive class cannot name it
// otherwise, as an explicit separator is rejected). Every punctuation
// character of a class is escaped, so none takes on an RE2 meaning, such as
// [: starting a POSIX class.
func globToRegexp(glob string, dos bool) (string, error) {
	separator, notSeparator := "/", "[^/]"
	// The JDK's own expression, written alongside, for the errors its
	// regular expression compiler finds
	jdkSeparator, jdkClass := "/", "[[^/]&&["
	sep := '/'
	if dos {
		separator, notSeparator = `\\`, `[^\\]`
		jdkSeparator, jdkClass = `\\`, `[[^\\]&&[`
		sep = '\\'
	}

	chars := []rune(glob)
	// units[k] is the number of UTF-16 code units in chars[:k]: the index of
	// chars[k] in the glob, as GlobSyntaxError.Index counts it. One more entry
	// stands past the end.
	units := make([]int, len(chars)+2)
	for k, c := range chars {
		units[k+1] = units[k] + max(utf16.RuneLen(c), 1)
	}
	units[len(chars)+1] = units[len(chars)] + 1

	next := func(i int) (rune, bool) {
		if i < len(chars) {
			return chars[i], true
		}
		return 0, false
	}
	// failAt fails at chars[k]; failBefore at the last code unit before
	// chars[i].
	failAt := func(description string, k int) (string, error) {
		return "", &GlobSyntaxError{Description: description, Pattern: glob, Index: units[k]}
	}
	failBefore := func(description string, i int) (string, error) {
		return "", &GlobSyntaxError{Description: description, Pattern: glob, Index: units[i] - 1}
	}

	var regex, jdk strings.Builder
	regex.WriteByte('^')
	jdk.WriteByte('^')
	inGroup := false
	// Whether the JDK's expression leaves a class unclosed
	unclosed := false

	for i := 0; i < len(chars); {
		c := chars[i]
		i++
		switch c {
		case '\\':
			// escape special characters
			escaped, ok := next(i)
			if !ok {
				return failBefore("No character to escape", i)
			}
			if strings.ContainsRune(globGlobMeta, escaped) || strings.ContainsRune(globRegexMeta, escaped) {
				regex.WriteByte('\\')
				jdk.WriteByte('\\')
			}
			regex.WriteRune(escaped)
			jdk.WriteRune(escaped)
			i++
		case '/':
			regex.WriteString(separator)
			jdk.WriteString(jdkSeparator)
		case '[':
			jdk.WriteString(jdkClass)
			class := globClass{}
			if n, _ := next(i); n == '^' {
				// a leading ^ is a character, not a negation
				class.add('^')
				jdk.WriteString(`\^`)
				i++
			} else {
				// negation
				if n, _ := next(i); n == '!' {
					class.negated = true
					jdk.WriteByte('^')
					i++
				}
				// hyphen allowed at start
				if n, _ := next(i); n == '-' {
					class.add('-')
					jdk.WriteByte('-')
					i++
				}
			}

			hasRangeStart := false
			var last rune
			closed := false
			for i < len(chars) {
				c := chars[i]
				i++
				if c == ']' {
					closed = true
					break
				}
				if c == '/' || (dos && c == '\\') {
					return failBefore("Explicit 'name separator' in class", i)
				}
				// The JDK escapes \, [ and && in its class
				if n, _ := next(i); c == '\\' || c == '[' || (c == '&' && n == '&') {
					jdk.WriteByte('\\')
				}
				jdk.WriteRune(c)
				if c == '-' {
					if !hasRangeStart {
						return failBefore("Invalid range", i)
					}
					end, ok := next(i)
					i++
					if !ok {
						break
					}
					if end == ']' {
						// "a-]": the hyphen is a character
						closed = true
						class.add('-')
						break
					}
					if end < last {
						return failAt("Invalid range", i-3)
					}
					// The JDK writes the range's end as it is
					jdk.WriteRune(end)
					if n, _ := next(i); end == '\\' && n == ']' {
						unclosed = true
					}
					class.extendLast(end)
					hasRangeStart = false
				} else {
					class.add(c)
					hasRangeStart = true
					last = c
				}
			}
			if !closed {
				return failBefore("Missing ']", i)
			}
			jdk.WriteString("]]")
			if class.empty() {
				// [] and [!]: the JDK's ] right after [ is a character
				unclosed = true
			} else {
				regex.WriteString(class.regexp(sep))
			}
		case '{':
			if inGroup {
				return failBefore("Cannot nest groups", i)
			}
			regex.WriteString("(?:(?:")
			jdk.WriteString("(?:(?:")
			inGroup = true
		case '}':
			if inGroup {
				regex.WriteString("))")
				jdk.WriteString("))")
				inGroup = false
			} else {
				regex.WriteString(`\}`)
				jdk.WriteByte('}')
			}
		case ',':
			if inGroup {
				regex.WriteString(")|(?:")
				jdk.WriteString(")|(?:")
			} else {
				regex.WriteByte(',')
				jdk.WriteByte(',')
			}
		case '*':
			if n, _ := next(i); n == '*' {
				// crosses directory boundaries
				regex.WriteString(".*")
				jdk.WriteString(".*")
				i++
			} else {
				// within directory boundary
				regex.WriteString(notSeparator)
				regex.WriteByte('*')
				jdk.WriteString(notSeparator)
				jdk.WriteByte('*')
			}
		case '?':
			regex.WriteString(notSeparator)
			jdk.WriteString(notSeparator)
		default:
			if strings.ContainsRune(globRegexMeta, c) {
				regex.WriteByte('\\')
				jdk.WriteByte('\\')
			}
			regex.WriteRune(c)
			jdk.WriteRune(c)
		}
	}

	if inGroup {
		return failBefore("Missing '}", len(chars))
	}
	if unclosed {
		jdk.WriteByte('$')
		expression := jdk.String()
		// The JDK's compiler counts the expression's code points, where its
		// glob translation counts UTF-16 code units
		return "", &GlobSyntaxError{
			Description: "Unclosed character class",
			Pattern:     expression,
			Index:       utf8.RuneCountInString(expression) - 1,
		}
	}
	regex.WriteByte('$')
	return regex.String(), nil
}

// globClass is a [...] class of a glob: its characters and ranges, in order.
type globClass struct {
	negated bool
	ranges  [][2]rune
}

func (c *globClass) add(r rune) {
	c.ranges = append(c.ranges, [2]rune{r, r})
}

// extendLast makes the last character added the start of a range to end.
func (c *globClass) extendLast(end rune) {
	c.ranges[len(c.ranges)-1][1] = end
}

func (c *globClass) empty() bool {
	return len(c.ranges) == 0
}

// regexp writes the class as an RE2 class that never matches sep.
func (c *globClass) regexp(sep rune) string {
	var b strings.Builder
	b.WriteByte('[')
	if c.negated {
		b.WriteByte('^')
	}
	for _, r := range c.ranges {
		lo, hi := r[0], r[1]
		if !c.negated && lo <= sep && sep <= hi {
			// Cut the separator out of the range
			if lo < sep {
				writeClassRange(&b, lo, sep-1)
			}
			if sep < hi {
				writeClassRange(&b, sep+1, hi)
			}
			continue
		}
		writeClassRange(&b, lo, hi)
	}
	if c.negated {
		writeClassRange(&b, sep, sep)
	}
	b.WriteByte(']')
	return b.String()
}

// writeClassRange writes one character, or a range, of an RE2 class.
func writeClassRange(b *strings.Builder, lo, hi rune) {
	writeClassChar(b, lo)
	if hi != lo {
		b.WriteByte('-')
		writeClassChar(b, hi)
	}
}

// writeClassChar writes one literal character of an RE2 class, escaping
// punctuation, which RE2 reads as itself after a backslash.
func writeClassChar(b *strings.Builder, r rune) {
	if r < utf8.RuneSelf && isASCIIPunct(byte(r)) {
		b.WriteByte('\\')
	}
	b.WriteRune(r)
}

func isASCIIPunct(c byte) bool {
	return (c >= '!' && c <= '/') || (c >= ':' && c <= '@') || (c >= '[' && c <= '`') || (c >= '{' && c <= '~')
}

// compileGlob compiles a glob pattern into a matcher: case-insensitive on
// Windows only, as the JDK's matcher is on the Windows file system.
func compileGlob(glob string) (*regexp.Regexp, error) {
	dos := runtime.GOOS == "windows"
	pattern, err := globToRegexp(glob, dos)
	if err != nil {
		return nil, err
	}
	if dos {
		pattern = "(?i)" + pattern
	}
	return regexp.Compile(pattern)
}
