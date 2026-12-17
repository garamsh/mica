package plugin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/garamsh/mvmd/lib/machineapi"
	libplugin "github.com/garamsh/mvmd/lib/plugin"
)

// Machines is what a build asks of the Machine API.
type Machines interface {
	CreateMachine(ctx context.Context, name string, spec machineapi.Spec) (machineapi.Machine, bool, error)
	Machine(ctx context.Context, name string) (machineapi.Machine, error)
	DeleteMachine(ctx context.Context, name string) error
	Exec(ctx context.Context, name string, r machineapi.ExecRequest) (machineapi.ExecResult, error)
	ReadFile(ctx context.Context, name, guestPath string) ([]byte, error)
	WriteFile(ctx context.Context, name, guestPath string, content []byte) error
}

// work is the builder's directory, under /tmp, a scratch tree the diff drops.
const work = "/tmp/mvmd-plugin"

// chunkBytes is the most one ReadFile reads, below machineapi.MaxGuestBytes.
const chunkBytes = 8 << 20

// Builder is a builder Machine's shape.
type Builder struct {
	API           Machines
	CPU           uint32
	MemoryBytes   uint64
	RootDiskBytes uint64
	// Progress receives a line per step; nil is none.
	Progress io.Writer
}

// Built is the outcome of a build on one base: the base it ran on and what it changed.
type Built struct {
	Base libplugin.Base
	Diff Diff
}

func (b Builder) say(format string, a ...any) {
	if b.Progress != nil {
		_, _ = fmt.Fprintf(b.Progress, format+"\n", a...)
	}
}

// Run installs steps in a builder Machine on image, a repository@sha256 reference, and writes the
// tar of what the plugin's layers keep to tarPath. The Machine is deleted whatever happens.
func (b Builder) Run(ctx context.Context, image string, steps []Step, tarPath string) (Built, error) {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := "plugin-build-" + hex.EncodeToString(suffix)
	spec := machineapi.Spec{
		Image: image, CPU: b.CPU, MemoryBytes: b.MemoryBytes, RootDiskBytes: b.RootDiskBytes,
		Command: []string{"/bin/sh", "-c", "exec sleep infinity"},
		NetworkPolicy: machineapi.NetworkPolicy{Egress: []machineapi.Rule{
			{Prefix: "0.0.0.0/0", Protocol: "any"}, {Prefix: "::/0", Protocol: "any"},
		}},
	}
	b.say("creating the builder Machine %s on %s", name, image)
	if _, _, err := b.API.CreateMachine(ctx, name, spec); err != nil {
		return Built{}, err
	}
	defer func() {
		// The build's context may have ended; the delete gets one of its own.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := b.API.DeleteMachine(dctx, name); err != nil {
			b.say("the builder Machine %s was not deleted: %v", name, err)
		}
	}()
	if err := b.waitRunning(ctx, name); err != nil {
		return Built{}, err
	}
	base, err := b.base(ctx, name, image)
	if err != nil {
		return Built{}, err
	}
	if _, err := b.sh(ctx, name, "mkdir -p "+work+" && "+SnapshotScript(work+"/before")); err != nil {
		return Built{}, err
	}
	var envs []map[string]string
	for i, s := range steps {
		if err := b.install(ctx, name, i, s, envs); err != nil {
			return Built{}, err
		}
		envs = append(envs, s.Feature.Metadata.ContainerEnv)
	}
	if _, err := b.sh(ctx, name, SnapshotScript(work+"/after")); err != nil {
		return Built{}, err
	}
	before, err := b.snapshot(ctx, name, work+"/before")
	if err != nil {
		return Built{}, err
	}
	after, err := b.snapshot(ctx, name, work+"/after")
	if err != nil {
		return Built{}, err
	}
	diff := Compare(before, after)
	for _, p := range diff.Dropped {
		b.say("left out of the layers, a machine's own secret: %s", p)
	}
	if err := diff.Err(); err != nil {
		return Built{}, err
	}
	if len(diff.Kept) == 0 {
		return Built{}, errors.New("the Features wrote nothing under /usr, /opt or /etc")
	}
	if err := b.API.WriteFile(ctx, name, work+"/list", diff.List()); err != nil {
		return Built{}, err
	}
	out, err := b.sh(ctx, name, "cd "+work+" && tar -C / --null --no-recursion -T list -cf layer.tar && sha256sum layer.tar")
	if err != nil {
		return Built{}, err
	}
	sum, _, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	b.say("copying %d entries", len(diff.Kept))
	if err := b.fetch(ctx, name, work+"/layer.tar", tarPath, sum); err != nil {
		return Built{}, err
	}
	return Built{Base: base, Diff: diff}, nil
}

func (b Builder) waitRunning(ctx context.Context, name string) error {
	deadline := time.Now().Add(5 * time.Minute)
	for {
		m, err := b.API.Machine(ctx, name)
		if err != nil {
			return err
		}
		switch m.Status.Phase {
		case machineapi.PhaseRunning:
			return nil
		case machineapi.PhaseFailed, machineapi.PhaseStopped, machineapi.PhaseLost:
			return fmt.Errorf("the builder Machine is %s", m.Status.Phase)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the builder Machine is still %s after five minutes", m.Status.Phase)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// sh runs script with sh -c in the Machine, args as $0 and on, and returns its standard output; a
// command that fails is an error ending with the end of its standard error.
func (b Builder) sh(ctx context.Context, name, script string, args ...string) ([]byte, error) {
	r, err := b.API.Exec(ctx, name, machineapi.ExecRequest{
		Command:        append([]string{"/bin/sh", "-c", script}, args...),
		TimeoutSeconds: machineapi.MaxExecSeconds,
	})
	if err != nil {
		return nil, err
	}
	if r.TimedOut {
		return nil, fmt.Errorf("a step of the build ran past %d seconds", machineapi.MaxExecSeconds)
	}
	if r.ExitCode != 0 {
		return nil, fmt.Errorf("a step of the build exited with %d: %s", r.ExitCode, tail(r.Stderr))
	}
	return r.Stdout, nil
}

// base reads the builder's os-release and architecture.
func (b Builder) base(ctx context.Context, name, image string) (libplugin.Base, error) {
	out, err := b.sh(ctx, name, ". /etc/os-release && printf '%s\\n%s\\n' \"$ID\" \"${VERSION_ID:-}\" && uname -m")
	if err != nil {
		return libplugin.Base{}, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		return libplugin.Base{}, fmt.Errorf("the base's os-release and architecture read as %q", out)
	}
	arch, ok := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[2]]
	if !ok {
		return libplugin.Base{}, fmt.Errorf("the base's architecture %q is neither x86_64 nor aarch64", lines[2])
	}
	return libplugin.Base{OSID: lines[0], OSVersionID: lines[1], Architecture: arch, Image: image}, nil
}

// install copies the Feature of step i to the Machine and runs its install.sh as root, with the
// options and the containerEnv of the Features before it. Its output stays in the Machine; only
// the end of it is shown when it fails.
func (b Builder) install(ctx context.Context, name string, i int, s Step, envs []map[string]string) error {
	b.say("installing %s %s (%s)", s.Feature.Metadata.ID, s.Feature.Metadata.Version, s.Feature.Ref)
	dir := fmt.Sprintf("%s/feature-%d", work, i)
	var dirs []string
	for _, p := range slices.Sorted(maps.Keys(s.Feature.Files)) {
		dirs = append(dirs, shellQuote(path.Dir(path.Join(dir, p))))
	}
	if _, err := b.sh(ctx, name, "mkdir -p "+strings.Join(slices.Compact(dirs), " ")); err != nil {
		return err
	}
	for _, p := range slices.Sorted(maps.Keys(s.Feature.Files)) {
		if err := b.API.WriteFile(ctx, name, path.Join(dir, p), s.Feature.Files[p]); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	env, err := EnvFile(envs, s.Options)
	if err != nil {
		return err
	}
	if err := b.API.WriteFile(ctx, name, dir+"/devcontainer-features.env", env); err != nil {
		return err
	}
	script := `cd "$0" && chmod -R u+x . && export _REMOTE_USER=root _REMOTE_USER_HOME=/root _CONTAINER_USER=root _CONTAINER_USER_HOME=/root && ` +
		`set -a && . ./devcontainer-features.env && set +a && ./install.sh > ../install.log 2>&1 || { rc=$?; tail -c 4096 ../install.log >&2; exit $rc; }`
	if _, err := b.sh(ctx, name, script, dir); err != nil {
		return fmt.Errorf("%s install.sh: %w", s.Feature.Metadata.ID, err)
	}
	return nil
}

// snapshot reads a snapshot file of the Machine.
func (b Builder) snapshot(ctx context.Context, name, guestPath string) (map[string]Entry, error) {
	f, err := os.CreateTemp("", "mvmctl-plugin-snapshot-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_ = f.Close()
	if err := b.fetch(ctx, name, guestPath, f.Name(), ""); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(f.Name())
	if err != nil {
		return nil, err
	}
	return ParseSnapshot(raw)
}

// fetch copies the Machine's file guestPath to the local file local in pieces ReadFile can carry,
// checking it against the SHA-256 sum when one is given.
func (b Builder) fetch(ctx context.Context, name, guestPath, local, sum string) error {
	out, err := b.sh(ctx, name, `rm -f "$0".part.* && split -b `+fmt.Sprint(chunkBytes)+` -d -a 5 "$0" "$0".part. && ls "$0".part.*`, guestPath)
	if err != nil {
		return err
	}
	f, err := os.Create(local)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	w := io.MultiWriter(f, h)
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		part := sc.Text()
		b, err := b.API.ReadFile(ctx, name, part)
		if err != nil {
			return fmt.Errorf("%s: %w", part, err)
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	if sum != "" && hex.EncodeToString(h.Sum(nil)) != sum {
		return fmt.Errorf("%s arrived with another SHA-256 than the builder's", guestPath)
	}
	return f.Close()
}
