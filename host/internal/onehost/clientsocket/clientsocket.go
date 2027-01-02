// Package clientsocket keeps the client sockets of one host and serves each: a
// Unix socket that opens the computers its object names, in the roles it names
// (ADR 0265 item 10). The socket is its clients' credential, so this package is
// both who they are and what they may do.
package clientsocket

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/garamsh/mica/lib/atomicfile"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/hostapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

// ErrNotFound is a call on a socket the host does not keep.
var ErrNotFound = errors.New("the host keeps no client socket of this name")

// InvalidError is a put of an object that names no socket the host could serve.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return e.Reason }

// record is a socket's file.
type record struct {
	Version int            `json:"version"`
	Socket  hostapi.Socket `json:"socket"`
}

const (
	recordVersion = 1
	suffix        = ".json"
	// file is the socket's own name, in the directory of its object's.
	file = "computer.sock"
	// mark is the file that says that the directory the sockets are served in is
	// mica-host's. No socket can have its name.
	mark = ".mica-host"
	// maxPath is the longest path a Unix socket may have on Linux.
	maxPath = 107
)

// Sockets are the client sockets of one host. An object is on the disk before
// its put is answered.
type Sockets struct {
	dir, served string
	log         *slog.Logger
	srv         *http.Server

	// changing is held through a put, a delete and the start, so that the
	// object, its file and the socket it is served on change together.
	changing sync.Mutex

	// mu guards what the calls on the sockets read. What is in held changes only
	// with changing held too.
	mu   sync.Mutex
	held map[string]*socket
	// conns are the connections there are.
	conns map[net.Conn]*connection
}

// Open reads the sockets kept under dir, which it makes when there is none, and
// serves none of them yet. Each will be served below served. A file it cannot
// read is an error that names it.
func Open(dir, served string, log *slog.Logger) (*Sockets, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("make the directory of the client sockets: %w", err)
	}
	s := &Sockets{dir: dir, served: served, log: log, held: map[string]*socket{}, conns: map[net.Conn]*connection{}}
	s.srv = s.server()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read the client sockets: %w", err)
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if strings.HasPrefix(entry.Name(), atomicfile.TempPrefix) {
			// A write that a crash cut off, which was never answered.
			if err := os.Remove(path); err != nil {
				return nil, fmt.Errorf("read the client sockets: %w", err)
			}
			continue
		}
		object, err := read(path)
		if err != nil {
			return nil, fmt.Errorf("read the client sockets: %s: %w", path, err)
		}
		s.held[object.Name] = &socket{object: object}
	}
	return s, nil
}

func read(path string) (hostapi.Socket, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return hostapi.Socket{}, err
	}
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return hostapi.Socket{}, err
	}
	if r.Version != recordVersion {
		return hostapi.Socket{}, fmt.Errorf("the format is version %d, and this release reads %d", r.Version, recordVersion)
	}
	if r.Socket.Name+suffix != filepath.Base(path) {
		return hostapi.Socket{}, fmt.Errorf("the file holds the socket %q", r.Socket.Name)
	}
	return r.Socket, nil
}

func (s *Sockets) write(object hostapi.Socket) error {
	raw, err := json.Marshal(record{Version: recordVersion, Socket: object})
	if err == nil {
		err = atomicfile.Write(filepath.Join(s.dir, object.Name+suffix), raw, 0o600)
	}
	if err != nil {
		return fmt.Errorf("write the client socket %s: %w", object.Name, err)
	}
	return nil
}

// path is where the socket named is served.
func (s *Sockets) path(name string) string { return filepath.Join(s.served, name, file) }

// view is the object as the host answers it.
func (s *Sockets) view(object hostapi.Socket) hostapi.Socket {
	object.Path = s.path(object.Name)
	return object
}

// check answers why no socket can be served as asked says.
func (s *Sockets) check(asked hostapi.Socket) error {
	invalid := func(format string, args ...any) error { return &InvalidError{fmt.Sprintf(format, args...)} }
	if wrong := validation.IsDNS1123Label(asked.Name); len(wrong) > 0 {
		return invalid("name: %q: %s", asked.Name, strings.Join(wrong, "; "))
	}
	if path := s.path(asked.Name); len(path) > maxPath {
		return invalid("name: the path %s is longer than the %d bytes a Unix socket's may have", path, maxPath)
	}
	if len(asked.Computers) == 0 {
		return invalid("computers: the socket opens none")
	}
	for i, c := range asked.Computers {
		if err := (nodeapi.Sandbox{Namespace: c.Namespace, Name: c.Name}).Validate(); err != nil {
			return invalid("computers[%d]: %v", i, err)
		}
	}
	for i, role := range asked.Roles {
		if role != computerapi.RoleAgent && role != computerapi.RolePerson {
			return invalid("roles[%d]: %q is neither %s nor %s", i, role, computerapi.RoleAgent, computerapi.RolePerson)
		}
	}
	for field, id := range map[string]*uint32{"user": asked.User, "group": asked.Group} {
		// The system reads this one as none given.
		if id != nil && *id == math.MaxUint32 {
			return invalid("%s: %d is no id", field, *id)
		}
	}
	return nil
}

// Put makes the socket asked, or changes the one that is there, serves it, and
// answers it and whether it was made. A change of the user or the group ends
// the connections there are, since they are of who could open it before.
func (s *Sockets) Put(asked hostapi.Socket) (kept hostapi.Socket, made bool, err error) {
	if err := s.check(asked); err != nil {
		return hostapi.Socket{}, false, err
	}
	asked.Path = ""
	s.changing.Lock()
	defer s.changing.Unlock()
	old := s.held[asked.Name]
	if old != nil && !sameOwner(old.object, asked) {
		s.end(old)
	}
	if old == nil || !reflect.DeepEqual(old.object, asked) {
		if err := s.write(asked); err != nil {
			if old != nil {
				// Nothing changed, so it is served as it was.
				err = errors.Join(err, s.start(old))
			}
			return hostapi.Socket{}, false, err
		}
	}
	next := old
	s.mu.Lock()
	if old == nil {
		next = &socket{}
		s.held[asked.Name] = next
	}
	next.object = asked
	s.mu.Unlock()
	return s.view(asked), old == nil, s.start(next)
}

func sameOwner(a, b hostapi.Socket) bool {
	return reflect.DeepEqual(a.User, b.User) && reflect.DeepEqual(a.Group, b.Group)
}

// Delete takes the socket off the host and ends its connections.
func (s *Sockets) Delete(name string) error {
	s.changing.Lock()
	defer s.changing.Unlock()
	held := s.held[name]
	if held == nil {
		return ErrNotFound
	}
	path := filepath.Join(s.dir, name+suffix)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the client socket %s: %w", name, err)
	}
	s.mu.Lock()
	delete(s.held, name)
	s.mu.Unlock()
	s.end(held)
	s.clear(name)
	return atomicfile.SyncDir(s.dir)
}

// Get answers a socket, or ErrNotFound.
func (s *Sockets) Get(name string) (hostapi.Socket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.held[name]
	if !ok {
		return hostapi.Socket{}, ErrNotFound
	}
	return s.view(held.object), nil
}

// List answers every socket by its name.
func (s *Sockets) List() []hostapi.Socket {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]hostapi.Socket, 0, len(s.held))
	for _, held := range s.held {
		list = append(list, s.view(held.object))
	}
	slices.SortFunc(list, func(a, b hostapi.Socket) int { return cmp.Compare(a.Name, b.Name) })
	return list
}
