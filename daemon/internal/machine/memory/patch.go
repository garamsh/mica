package memory

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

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

// Rewrite is a unified diff that turns a file whose content is from into one
// whose content is to: every line of from removed, every line of to added,
// each marked when it has no newline at its end.
func Rewrite(from, to string) []byte {
	var b bytes.Buffer
	fromLines, toLines := splitLines([]byte(from)), splitLines([]byte(to))
	fmt.Fprintf(&b, "@@ -1,%d +1,%d @@\n", len(fromLines), len(toLines))
	write := func(mark byte, lines [][]byte) {
		for _, l := range lines {
			b.WriteByte(mark)
			b.Write(l)
			if !bytes.HasSuffix(l, []byte("\n")) {
				b.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	write('-', fromLines)
	write('+', toLines)
	return b.Bytes()
}
