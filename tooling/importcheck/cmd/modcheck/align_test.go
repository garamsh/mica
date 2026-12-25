package main

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garamsh/mica/tooling/importcheck/internal/modcheck"
)

// write makes each file of files, keyed by its path under root.
func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// offline keeps the go command from the network and from the user's module cache.
func offline(t *testing.T, proxy string) {
	t.Helper()
	t.Setenv("GOPROXY", proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOFLAGS", "-modcacherw")
	t.Setenv("GOTOOLCHAIN", "local")
}

func TestTidy_TellsADiffFromAFailure(t *testing.T) {
	offline(t, "off")
	root := t.TempDir()
	write(t, root, map[string]string{
		"untidy/go.mod": "module example.com/untidy\n\ngo 1.26.0\n\nrequire example.com/unused v1.0.0\n\nreplace example.com/unused => ../unused\n",
		"untidy/a.go":   "package untidy\n",
		"unused/go.mod": "module example.com/unused\n\ngo 1.26.0\n",
		"broken/go.mod": "module example.com/broken\n\ngo 1.26.0\n",
		"broken/a.go":   "package broken\n\nimport _ \"example.com/absent\"\n",
	})
	if done, err := tidy(root, []string{"unused", "untidy"}); done || err != nil {
		t.Errorf("tidy of an untidy module = %v, %v; want false, nil", done, err)
	}
	done, err := tidy(root, []string{"broken"})
	if done || err == nil || !strings.Contains(err.Error(), "example.com/absent") {
		t.Errorf("tidy of a module that cannot be tidied = %v, %v; want the go command's error", done, err)
	}
}

// publish adds a version of a module, holding files and a go.mod that ends in requires, to the
// module proxy under dir.
func publish(t *testing.T, dir, path, version, requires string, files map[string]string) {
	t.Helper()
	gomod := "module " + path + "\n\ngo 1.26.0\n" + requires
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	add := func(name, content string) {
		f, err := w.Create(path + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	add("go.mod", gomod)
	for name, content := range files {
		add(name, content)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	write(t, dir, map[string]string{
		path + "/@v/" + version + ".info": `{"Version":"` + version + `"}`,
		path + "/@v/" + version + ".mod":  gomod,
		path + "/@v/" + version + ".zip":  archive.String(),
	})
}

// Raising x in a raises y there, which c requires too: only a second pass can spread it.
func TestAlign_SpreadsWhatARaiseRaises(t *testing.T) {
	proxy := t.TempDir()
	publish(t, proxy, "example.com/y", "v1.0.0", "", map[string]string{"p.go": "package y\n"})
	publish(t, proxy, "example.com/y", "v1.1.0", "", map[string]string{"p.go": "package y\n"})
	publish(t, proxy, "example.com/x", "v1.0.0", "", map[string]string{"p.go": "package x\n"})
	publish(t, proxy, "example.com/x", "v1.1.0", "\nrequire example.com/y v1.1.0\n", map[string]string{
		"p.go": "package x\n\nimport _ \"example.com/y\"\n",
	})
	offline(t, "file://"+filepath.ToSlash(proxy))
	root := t.TempDir()
	write(t, root, map[string]string{
		"go.work":  "go 1.26.0\n\nuse (\n\t./a\n\t./b\n\t./c\n)\n",
		"a/go.mod": "module example.com/a\n\ngo 1.26.0\n\nrequire example.com/x v1.0.0\n",
		"a/a.go":   "package a\n\nimport _ \"example.com/x\"\n",
		"b/go.mod": "module example.com/b\n\ngo 1.26.0\n\nrequire example.com/x v1.1.0\n",
		"b/b.go":   "package b\n\nimport _ \"example.com/x\"\n",
		"c/go.mod": "module example.com/c\n\ngo 1.26.0\n\nrequire example.com/y v1.0.0\n",
		"c/c.go":   "package c\n\nimport _ \"example.com/y\"\n",
	})

	if err := align(root, nil); err != nil {
		t.Fatal(err)
	}
	res, err := modcheck.Check(root)
	if err != nil || len(res.Skews) != 0 {
		t.Errorf("modules after align: skews %v, %v; want none", res.Skews, err)
	}
}
