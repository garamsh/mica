// Package store keeps the Sandboxes of one host without Kubernetes, each as
// one file with what its keeper has recorded of its containers (ADR 0264 items
// 3 and 4). It is where the node agent's packages read and write what they
// read and write at a cluster's API server.
package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/lib/atomicfile"
	"github.com/garamsh/mica/lib/nodeapi"
)

// ErrDeleting is a change of a Sandbox whose delete has begun.
var ErrDeleting = errors.New("the Sandbox is being deleted")

// RefusedError is a put that asks for what one host does not do, or for a
// change of what does not change.
type RefusedError struct{ Refusals []admission.Refusal }

func (e *RefusedError) Error() string {
	said := make([]string, len(e.Refusals))
	for i, r := range e.Refusals {
		said[i] = r.String()
	}
	return strings.Join(said, "; ")
}

// Container is what the keeper records of one container of a computer before
// it acts on it.
type Container struct {
	// Attempt counts the times the container was made anew, and is part of
	// the name its VM knows it by.
	Attempt int `json:"attempt"`
	// Done says an init container ended well, and is not run again.
	Done bool `json:"done,omitempty"`
}

// record is a Sandbox's file.
type record struct {
	Version int             `json:"version"`
	Sandbox v1beta1.Sandbox `json:"sandbox"`
	// Own are the annotations the host itself wrote, which the object shows
	// beside those it was put with.
	Own map[string]string `json:"ownAnnotations,omitempty"`
	// Containers are by the container's name in the Pod template.
	Containers map[string]Container `json:"containers,omitempty"`
}

const recordVersion = 1

// view answers the Sandbox as the host shows it.
func (r *record) view() *v1beta1.Sandbox {
	s := r.Sandbox.DeepCopy()
	s.TypeMeta = metav1.TypeMeta{APIVersion: v1beta1.GroupVersion.String(), Kind: "Sandbox"}
	if len(r.Own) > 0 {
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		maps.Copy(s.Annotations, r.Own)
	}
	return s
}

func (r *record) clone() *record {
	return &record{Version: recordVersion, Sandbox: *r.Sandbox.DeepCopy(), Own: maps.Clone(r.Own), Containers: maps.Clone(r.Containers)}
}

// Store holds the Sandboxes. A change is on the disk before it is answered,
// and one that could not be written is not made.
type Store struct {
	dir string
	now func() time.Time
	// open holds the lock on dir until it is closed.
	open *os.File

	mu   sync.Mutex
	held map[nodeapi.Sandbox]*record
}

// Open reads the Sandboxes kept under dir, which it makes when there is none.
// A file it cannot read is an error that names it: a computer that is passed
// over would run with nobody to keep it. So is a dir that another Store has
// open: two keepers would make and delete the same computers.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("make the directory of the Sandboxes: %w", err)
	}
	open, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open the directory of the Sandboxes: %w", err)
	}
	s := &Store{dir: dir, now: time.Now, open: open, held: map[nodeapi.Sandbox]*record{}}
	if err := syscall.Flock(int(open.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		s.Close()
		return nil, fmt.Errorf("%s: another program keeps its Sandboxes here: %w", dir, err)
	}
	if err := s.read(); err != nil {
		s.Close()
		return nil, fmt.Errorf("read the Sandboxes: %w", err)
	}
	return s, nil
}

// Close gives the directory up to another Store.
func (s *Store) Close() { _ = s.open.Close() }

// read fills s with what its directory holds.
func (s *Store) read() error {
	return filepath.WalkDir(s.dir, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil || entry.IsDir():
			return err
		case strings.HasPrefix(entry.Name(), atomicfile.TempPrefix):
			// A write that a crash cut off, which was never answered.
			return os.Remove(path)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var r record
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if r.Version != recordVersion {
			return fmt.Errorf("%s: the format is version %d, and this release reads %d", path, r.Version, recordVersion)
		}
		ref := refOf(&r.Sandbox)
		if s.path(ref) != path {
			return fmt.Errorf("%s: the file holds the Sandbox %s/%s", path, ref.Namespace, ref.Name)
		}
		s.held[ref] = &r
		return nil
	})
}

func refOf(sandbox *v1beta1.Sandbox) nodeapi.Sandbox {
	return nodeapi.Sandbox{Namespace: sandbox.Namespace, Name: sandbox.Name}
}

func (s *Store) path(ref nodeapi.Sandbox) string {
	return filepath.Join(s.dir, ref.Namespace, ref.Name+".json")
}

// write puts next in the place of the record of ref. The caller holds s.mu.
func (s *Store) write(ref nodeapi.Sandbox, next *record) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("write the Sandbox %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	path := s.path(ref)
	if err := os.Mkdir(filepath.Dir(path), 0o700); err == nil {
		// The directory's own name is on the disk before the file in it is.
		err = syncDir(s.dir)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("write the Sandbox %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	if err := atomicfile.Write(path, raw, 0o600); err != nil {
		return fmt.Errorf("write the Sandbox %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	s.held[ref] = next
	return nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// Put makes the Sandbox asked, or changes the operatingMode, labels and
// annotations of the one that is there, and answers it as it is kept and
// whether it was made. check answers why this host refuses a Sandbox, nil when
// it does not, and is told whether one is there already. The status, the times
// of its making and delete and the annotations the host wrote are the host's
// own: a put neither sets nor takes off one.
func (s *Store) Put(asked *v1beta1.Sandbox, check func(asked *v1beta1.Sandbox, there bool) error) (kept *v1beta1.Sandbox, made bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := refOf(asked)
	old, there := s.held[ref]
	asked = asked.DeepCopy()
	if there {
		for key, value := range old.Own {
			if asked.Annotations[key] == value {
				delete(asked.Annotations, key)
			}
		}
	}
	if err := check(asked, there); err != nil {
		return nil, false, err
	}
	if there && !old.Sandbox.DeletionTimestamp.IsZero() {
		return nil, false, ErrDeleting
	}
	var is metav1.ObjectMeta
	if there {
		is = old.Sandbox.ObjectMeta
	}
	if asked.UID != "" && asked.UID != is.UID || asked.ResourceVersion != "" && asked.ResourceVersion != is.ResourceVersion {
		return nil, false, node.ErrSandboxConflict
	}
	if !there {
		next := &record{Version: recordVersion, Sandbox: v1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{
			Namespace: ref.Namespace, Name: ref.Name, Labels: asked.Labels, Annotations: asked.Annotations,
			UID: types.UID(uuid.NewString()), ResourceVersion: "1", CreationTimestamp: metav1.NewTime(s.now().UTC().Truncate(time.Second)),
		}, Spec: asked.Spec}}
		if err := s.write(ref, next); err != nil {
			return nil, false, err
		}
		return next.view(), true, nil
	}
	if refusals := changed(&old.Sandbox, asked); len(refusals) > 0 {
		return nil, false, &RefusedError{refusals}
	}
	next := old.clone()
	next.Sandbox.Spec.OperatingMode = asked.Spec.OperatingMode
	next.Sandbox.Labels, next.Sandbox.Annotations = asked.Labels, asked.Annotations
	if equality.Semantic.DeepEqual(next, old) {
		return old.view(), false, nil
	}
	next.step()
	if err := s.write(ref, next); err != nil {
		return nil, false, err
	}
	return next.view(), false, nil
}

// changed answers the fields a put would change that do not change.
func changed(old, asked *v1beta1.Sandbox) []admission.Refusal {
	const reason = "the field does not change once the computer is made: delete the Sandbox and put another"
	var refusals []admission.Refusal
	if !equality.Semantic.DeepEqual(old.Spec.PodTemplate, asked.Spec.PodTemplate) {
		refusals = append(refusals, admission.Refusal{Field: "spec.podTemplate", Reason: reason})
	}
	rest := *asked.Spec.DeepCopy()
	rest.PodTemplate, rest.OperatingMode = old.Spec.PodTemplate, old.Spec.OperatingMode
	if !equality.Semantic.DeepEqual(old.Spec, rest) {
		refusals = append(refusals, admission.Refusal{Field: "spec", Reason: reason})
	}
	return refusals
}

// step gives the record its next resource version.
func (r *record) step() {
	version, _ := strconv.ParseUint(r.Sandbox.ResourceVersion, 10, 64)
	r.Sandbox.ResourceVersion = strconv.FormatUint(version+1, 10)
}

// Get answers a Sandbox, or node.ErrSandboxNotFound.
func (s *Store) Get(ref nodeapi.Sandbox) (*v1beta1.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.held[ref]
	if !ok {
		return nil, node.ErrSandboxNotFound
	}
	return r.view(), nil
}

// List answers the Sandboxes of a namespace, and of every one where it is
// empty, by their namespace and name.
func (s *Store) List(namespace string) []*v1beta1.Sandbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*v1beta1.Sandbox, 0, len(s.held))
	for ref, r := range s.held {
		if namespace == "" || ref.Namespace == namespace {
			list = append(list, r.view())
		}
	}
	slices.SortFunc(list, func(a, b *v1beta1.Sandbox) int {
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	return list
}

// change writes what edit makes of the record of ref, unless uid is set and
// another's. An edit that changes nothing writes nothing.
func (s *Store) change(ref nodeapi.Sandbox, uid types.UID, edit func(*record) error) (*record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.held[ref]
	if !ok || uid != "" && old.Sandbox.UID != uid {
		return nil, node.ErrSandboxNotFound
	}
	next := old.clone()
	if err := edit(next); err != nil {
		return nil, err
	}
	if equality.Semantic.DeepEqual(next, old) {
		return old, nil
	}
	// What the keeper records for itself is no change of the object.
	if !equality.Semantic.DeepEqual(next.view(), old.view()) {
		next.step()
	}
	if err := s.write(ref, next); err != nil {
		return nil, err
	}
	return next, nil
}

// Delete begins the delete of a Sandbox and answers it: the keeper ends the
// computer, and then calls Remove. A second call changes nothing.
func (s *Store) Delete(ref nodeapi.Sandbox) (*v1beta1.Sandbox, error) {
	r, err := s.change(ref, "", func(r *record) error {
		if r.Sandbox.DeletionTimestamp.IsZero() {
			now := metav1.NewTime(s.now().UTC().Truncate(time.Second))
			r.Sandbox.DeletionTimestamp = &now
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r.view(), nil
}

// Remove takes the Sandbox of uid off the host, once nothing of its computer
// is left. One that is gone is left so.
func (s *Store) Remove(ref nodeapi.Sandbox, uid types.UID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.held[ref]; !ok || r.Sandbox.UID != uid {
		return nil
	}
	path := s.path(ref)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the Sandbox %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	delete(s.held, ref)
	return syncDir(filepath.Dir(path))
}

// Containers answers what is recorded of the containers of the Sandbox of uid,
// by their names.
func (s *Store) Containers(ref nodeapi.Sandbox, uid types.UID) map[string]Container {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.held[ref]; ok && r.Sandbox.UID == uid {
		return maps.Clone(r.Containers)
	}
	return nil
}

// SetContainer records c of the container named of the Sandbox of uid.
func (s *Store) SetContainer(ref nodeapi.Sandbox, uid types.UID, name string, c Container) error {
	_, err := s.change(ref, uid, func(r *record) error {
		if r.Containers == nil {
			r.Containers = map[string]Container{}
		}
		r.Containers[name] = c
		return nil
	})
	return err
}

// Sandbox answers what the node agent's packages read of a Sandbox.
func (s *Store) Sandbox(_ context.Context, ref nodeapi.Sandbox) (node.SandboxObject, error) {
	sandbox, err := s.Get(ref)
	if err != nil {
		return node.SandboxObject{}, err
	}
	return node.SandboxObject{
		UID: string(sandbox.UID), ResourceVersion: sandbox.ResourceVersion, Labels: sandbox.Labels, Annotations: sandbox.Annotations,
		Conditions: sandbox.Status.Conditions, OperatingMode: string(sandbox.Spec.OperatingMode), Deleting: !sandbox.DeletionTimestamp.IsZero(),
	}, nil
}

// SetAnnotation writes an annotation of the host's own.
func (s *Store) SetAnnotation(_ context.Context, ref nodeapi.Sandbox, resourceVersion, key string, value *string) (string, error) {
	return s.setAt(ref, resourceVersion, func(r *record) {
		if value == nil {
			delete(r.Own, key)
			return
		}
		if r.Own == nil {
			r.Own = map[string]string{}
		}
		r.Own[key] = *value
	})
}

// SetConditions replaces the conditions of the Sandbox's status.
func (s *Store) SetConditions(_ context.Context, ref nodeapi.Sandbox, resourceVersion string, conditions []metav1.Condition) (string, error) {
	return s.setAt(ref, resourceVersion, func(r *record) { r.Sandbox.Status.Conditions = slices.Clone(conditions) })
}

// setAt makes edit against the resource version that was read, so that it
// undoes no other's, and answers the new one.
func (s *Store) setAt(ref nodeapi.Sandbox, resourceVersion string, edit func(*record)) (string, error) {
	r, err := s.change(ref, "", func(r *record) error {
		if r.Sandbox.ResourceVersion != resourceVersion {
			return node.ErrSandboxConflict
		}
		edit(r)
		return nil
	})
	if err != nil {
		return "", err
	}
	return r.Sandbox.ResourceVersion, nil
}

// Pod answers the Pod of a computer: on one host it is the Sandbox's Pod
// template under the Sandbox's own name and uid.
func (s *Store) Pod(_ context.Context, namespace, name string) (node.Pod, error) {
	sandbox, err := s.Get(nodeapi.Sandbox{Namespace: namespace, Name: name})
	if err != nil {
		return node.Pod{}, node.ErrPodNotFound
	}
	return node.Pod{UID: string(sandbox.UID), Annotations: sandbox.Spec.PodTemplate.ObjectMeta.Annotations, Spec: sandbox.Spec.PodTemplate.Spec}, nil
}

var (
	_ node.SandboxWriter = (*Store)(nil)
	_ node.PodReader     = (*Store)(nil)
)
