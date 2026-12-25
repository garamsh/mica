package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/garamsh/mica/tooling/importcheck/internal/modcheck"
	"github.com/garamsh/mica/tooling/importcheck/internal/workspace"
)

// passes bounds align: raising one dependency can raise another, which the next pass spreads.
const passes = 5

// align raises the lower modules of each skew and tidies every module of go.work, until no skew is
// left and every module is tidy. One round of tidy is not enough: a module tidied before one it
// requires through a replace line is left behind by that one's tidy. It tidies even with no skew,
// since a bump in one module leaves the go.sum of the modules that require it through a replace
// line behind.
//
// `go work sync` is not used: run after a bump, it also adds requirements to modules that
// `go mod tidy` does not need.
func align(root string, published []string) error {
	work, err := workspace.Read(root)
	if err != nil {
		return err
	}
	for pass := 1; pass <= passes; pass++ {
		res, err := modcheck.Check(root, published...)
		if err != nil {
			return err
		}
		upgrades := modcheck.Upgrades(res.Skews)
		for _, dir := range work.Use {
			if args := upgrades[dir]; len(args) > 0 {
				if err := goIn(root, dir, append([]string{"get"}, args...)...); err != nil {
					return err
				}
			}
		}
		for _, dir := range work.Use {
			if err := goIn(root, dir, "mod", "tidy"); err != nil {
				return err
			}
		}
		res, err = modcheck.Check(root, published...)
		if err != nil {
			return err
		}
		if len(res.Skews) > 0 {
			continue
		}
		done, err := tidy(root, work.Use)
		if err != nil {
			return err
		}
		if done {
			fmt.Printf("modcheck: tidied %d module(s) in %d pass(es)\n", len(work.Use), pass)
			return nil
		}
	}
	return fmt.Errorf("the modules still disagree or are untidy after %d passes", passes)
}

// tidy reports whether `go mod tidy` would leave every module as it is. With -diff the go command
// exits non-zero both for a diff, which it prints to standard output, and for a failure.
func tidy(root string, dirs []string) (bool, error) {
	for _, dir := range dirs {
		cmd := exec.Command("go", "mod", "tidy", "-diff")
		cmd.Dir = filepath.Join(root, filepath.FromSlash(dir))
		cmd.Env = append(os.Environ(), "GOWORK=off")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if len(out) > 0 {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("go mod tidy -diff in %s: %w: %s", dir, err, stderr.String())
		}
	}
	return true, nil
}

// goIn runs the go command in the module at dir, outside the workspace, which would answer for
// every module at once.
func goIn(root, dir string, args ...string) error {
	cmd := exec.Command("go", args...)
	cmd.Dir = filepath.Join(root, filepath.FromSlash(dir))
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s in %s: %w", args[0], dir, err)
	}
	return nil
}
