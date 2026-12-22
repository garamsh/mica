package nodeauth

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
)

// recheckEvery is how often a watched file's stat is compared, at most.
var recheckEvery = time.Second

// fileStamp tells a changed file from an unchanged one, a Secret volume's
// swapped symlink included.
type fileStamp struct {
	modTime time.Time
	size    int64
	inode   uint64
}

func stampOf(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	s := fileStamp{modTime: fi.ModTime(), size: fi.Size()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.inode = st.Ino
	}
	return s, nil
}

// watchedFiles is a value parsed from files, parsed again when any of them
// changes (ADR 0125 item 5). A change that does not parse keeps the last
// value that did.
type watchedFiles[T any] struct {
	paths []string
	parse func(contents [][]byte) (T, error)

	mu      sync.Mutex
	checked time.Time
	stamps  []fileStamp
	value   T
	loaded  bool
}

// watch parses paths now, failing if they do not parse.
func watch[T any](parse func([][]byte) (T, error), paths ...string) (*watchedFiles[T], error) {
	w := &watchedFiles[T]{paths: paths, parse: parse}
	if _, err := w.get(); err != nil {
		return nil, err
	}
	return w, nil
}

// get answers the value of the files as they are now.
func (w *watchedFiles[T]) get() (T, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if w.loaded && now.Sub(w.checked) < recheckEvery {
		return w.value, nil
	}
	w.checked = now
	stamps := make([]fileStamp, len(w.paths))
	for i, p := range w.paths {
		s, err := stampOf(p)
		if err != nil {
			return w.stale(err)
		}
		stamps[i] = s
	}
	if w.loaded && equalStamps(stamps, w.stamps) {
		return w.value, nil
	}
	contents := make([][]byte, len(w.paths))
	for i, p := range w.paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return w.stale(err)
		}
		contents[i] = b
	}
	v, err := w.parse(contents)
	if err != nil {
		return w.stale(fmt.Errorf("%v: %w", w.paths, err))
	}
	w.value, w.stamps, w.loaded = v, stamps, true
	return v, nil
}

// stale answers the last good value while there is one, so a file caught
// half-written does not refuse calls; the first load has none.
func (w *watchedFiles[T]) stale(err error) (T, error) {
	if w.loaded {
		return w.value, nil
	}
	var zero T
	return zero, err
}

func equalStamps(a, b []fileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// watchKeyPair watches a PEM certificate and key.
func watchKeyPair(p KeyPair) (*watchedFiles[*tls.Certificate], error) {
	return watch(func(c [][]byte) (*tls.Certificate, error) {
		pair, err := tls.X509KeyPair(c[0], c[1])
		if err != nil {
			return nil, err
		}
		return &pair, nil
	}, p.CertFile, p.KeyFile)
}

// watchCertPool watches a PEM bundle of CA certificates.
func watchCertPool(path string) (*watchedFiles[*x509.CertPool], error) {
	return watch(func(c [][]byte) (*x509.CertPool, error) {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(c[0]) {
			return nil, errors.New("no PEM certificate in the bundle")
		}
		return pool, nil
	}, path)
}
