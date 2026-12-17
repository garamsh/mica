package runtimeapifake

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// compileGlob turns a Search pattern into a regular expression matched against a path relative to
// the searched directory, with "/" a literal separator as the Guest Agent's glob has it: "*" and
// "?" do not cross "/", "**" as a whole component does, and "{a,b}" and "[ab]" (or "[!ab]") are
// supported.
func compileGlob(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	depth := 0
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '*' && strings.HasPrefix(pattern[i:], "**") && (i == 0 || pattern[i-1] == '/'):
			rest := pattern[i+2:]
			switch {
			case rest == "":
				b.WriteString(".*")
				i++
			case rest[0] == '/':
				b.WriteString("(?:.*/)?")
				i += 2
			default:
				b.WriteString("[^/]*")
				i++
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				return nil, errors.New("unclosed character class; missing ']'")
			}
			class := pattern[i+1 : i+1+end]
			if class == "" || class == "!" {
				return nil, errors.New("empty character class")
			}
			if class[0] == '!' {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += end + 1
		case c == '{':
			depth++
			b.WriteString("(?:")
		case c == '}':
			if depth == 0 {
				return nil, errors.New("unopened alternate group; missing '{'")
			}
			depth--
			b.WriteString(")")
		case c == ',' && depth > 0:
			b.WriteString("|")
		case c == '\\':
			if i+1 == len(pattern) {
				return nil, errors.New(`dangling '\'`)
			}
			i++
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if depth > 0 {
		return nil, errors.New("unclosed alternate group; missing '}'")
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// applyUnifiedDiff applies a unified diff, as the Guest Agent's Patch file takes one, to content:
// each hunk's context and removed lines must be at its place, or the diff does not apply.
func applyUnifiedDiff(content, diff []byte) ([]byte, error) {
	old := splitLines(content)
	var out [][]byte
	next := 0 // the index in old of the first line not yet copied
	lines := splitLines(diff)
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if bytes.HasPrefix(line, []byte("--- ")) || bytes.HasPrefix(line, []byte("+++ ")) {
			continue
		}
		if !bytes.HasPrefix(line, []byte("@@ -")) {
			return nil, fmt.Errorf("line %d is no hunk header", i+1)
		}
		start, err := hunkStart(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		if start < next || start > len(old) {
			return nil, fmt.Errorf("line %d: the hunk starts outside the file", i+1)
		}
		out = append(out, old[next:start]...)
		next = start
		for i+1 < len(lines) && !bytes.HasPrefix(lines[i+1], []byte("@@ ")) {
			i++
			body := lines[i]
			if bytes.HasPrefix(body, []byte(`\`)) {
				// "\ No newline at end of file" ends the line before it without a newline.
				if n := len(out); n > 0 && bytes.HasPrefix(lines[i-1], []byte("+")) {
					out[n-1] = bytes.TrimSuffix(out[n-1], []byte("\n"))
				}
				continue
			}
			if len(body) == 0 {
				return nil, fmt.Errorf("line %d is empty", i+1)
			}
			text := body[1:]
			switch body[0] {
			case ' ', '-':
				if next >= len(old) || !bytes.Equal(bytes.TrimSuffix(old[next], []byte("\n")), bytes.TrimSuffix(text, []byte("\n"))) {
					return nil, fmt.Errorf("line %d does not match the file", i+1)
				}
				if body[0] == ' ' {
					out = append(out, old[next])
				}
				next++
			case '+':
				out = append(out, text)
			default:
				return nil, fmt.Errorf("line %d is neither context, a removal nor an addition", i+1)
			}
		}
	}
	out = append(out, old[next:]...)
	return bytes.Join(out, nil), nil
}

// hunkStart is the index of the first old line a "@@ -l,s +l,s @@" header names.
func hunkStart(header []byte) (int, error) {
	field, _, _ := strings.Cut(strings.TrimPrefix(string(header), "@@ -"), " ")
	first, count, hasCount := strings.Cut(field, ",")
	n, err := strconv.Atoi(first)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("the hunk header %q names no line", header)
	}
	if hasCount && count == "0" {
		return n, nil // an empty old range names the line after which it inserts
	}
	return max(n-1, 0), nil
}

// splitLines splits b after each newline, keeping it; a last line without one is kept as it is.
func splitLines(b []byte) [][]byte {
	lines := bytes.SplitAfter(b, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	return lines
}
