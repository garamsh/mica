package waylandwindow

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// symbols are the characters of a key without and with Shift, or 0.
type symbols [2]rune

var (
	keycode = regexp.MustCompile(`(?m)^\s*(<[^>]+>)\s*=\s*(\d+);`)
	keyOf   = regexp.MustCompile(`key\s+(<[^>]+>)\s*\{[^\[]*?(?:symbols\[(?:Group)?1\]\s*=\s*)?\[([^\]]*)\]`)
)

// named are the characters whose keysym has a name that is neither the character nor its number.
var named = map[string]rune{
	"Return": '\n', "Tab": '\t', "space": ' ', "exclam": '!', "quotedbl": '"', "numbersign": '#', "dollar": '$',
	"percent": '%', "ampersand": '&', "apostrophe": '\'', "parenleft": '(', "parenright": ')', "asterisk": '*',
	"plus": '+', "comma": ',', "minus": '-', "period": '.', "slash": '/', "colon": ':', "semicolon": ';',
	"less": '<', "equal": '=', "greater": '>', "question": '?', "at": '@', "bracketleft": '[', "backslash": '\\',
	"bracketright": ']', "asciicircum": '^', "underscore": '_', "grave": '`', "braceleft": '{', "bar": '|',
	"braceright": '}', "asciitilde": '~', "ssharp": 'ß', "adiaeresis": 'ä', "Adiaeresis": 'Ä', "ntilde": 'ñ', "Ntilde": 'Ñ',
}

func character(name string) rune {
	if c, ok := named[name]; ok {
		return c
	}
	if len(name) == 1 {
		return rune(name[0])
	}
	if number, ok := strings.CutPrefix(name, "U"); ok {
		if c, err := strconv.ParseUint(number, 16, 21); err == nil {
			return rune(c)
		}
	}
	return 0
}

// parse reads what each key writes from a keymap as a compositor gives it: every key with its first
// group's symbols, and no include. The keys are named by their evdev codes.
func parse(keymap string) (map[uint32]symbols, error) {
	names := map[string]uint32{}
	for _, m := range keycode.FindAllStringSubmatch(keymap, -1) {
		if code, err := strconv.ParseUint(m[2], 10, 32); err == nil && code >= firstKey {
			names[m[1]] = uint32(code) - firstKey
		}
	}
	keys := map[uint32]symbols{}
	for _, m := range keyOf.FindAllStringSubmatch(keymap, -1) {
		code, ok := names[m[1]]
		if !ok {
			continue
		}
		var of symbols
		levels := strings.Split(m[2], ",")
		for level := range of {
			// A key of one level writes the same with Shift.
			of[level] = character(strings.TrimSpace(levels[min(level, len(levels)-1)]))
		}
		keys[code] = of
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("the compositor's keymap has no key: %.200q", keymap)
	}
	return keys, nil
}

// writes answers the character of a key in a state of Shift and Caps Lock.
func (s symbols) writes(shift, lock bool) rune {
	if lock && s[0] != s[1] && unicode.ToUpper(s[0]) == s[1] {
		shift = !shift
	}
	if shift {
		return s[1]
	}
	return s[0]
}
