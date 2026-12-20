package command

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// passphrase reads a passphrase from a file, without its trailing newline.
func passphrase(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the passphrase file: %w", err)
	}
	p := strings.TrimRight(string(b), "\r\n")
	if p == "" {
		return "", errors.New("the passphrase file is empty")
	}
	return p, nil
}
