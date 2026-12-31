package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/garamsh/mica/lib/plugin"
	v1alpha2 "github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// bakeRelease is the release of the runtime API whose snapshot records the
// layers its Machine holds and whose restore attaches them again, so that a
// template snapshot can bake plugins (ADR 0184).
const bakeRelease = 9

// bakeAsks is how many asks in a day make the node snapshot a combination of
// baked plugins no template prebakes (ADR 0122 item 7).
const bakeAsks = 3

// askWindow is the day over which asks are counted.
const askWindow = 24 * time.Hour

// maxPrebakes is the most combinations one sandbox.garam.sh/prebake lists.
const maxPrebakes = 16

// prebake is a combination a template's sandbox.garam.sh/prebake lists, waiting
// for its plugins' pulls before it is queued: the template's own job, the
// handler's runtime info and the combination's plugins.
type prebake struct {
	job    templateJob
	info   *v1alpha2.GetRuntimeInfoResponse
	wanted []wantedPlugin
}

// bakes says whether a plugin is baked into a template snapshot: one that
// starts services, and needs no hardware, which a template's VM is not given.
// Any other is attached after a restore.
func bakes(c plugin.Config) bool {
	return len(c.Services) > 0 && !c.Engine && !c.Requires.NestedVirtualization && !c.Requires.GPU
}

// bakedOf answers the plugins of wanted a template snapshot bakes, in its
// order, from the pulls the node has made, and false while an enabled plugin
// pinned by digest has not been pulled yet, so which bake is not known. It
// starts no pull. A handler before bakeRelease, or a node without plugins,
// bakes none.
func (t *Templates) bakedOf(wanted []wantedPlugin, release uint32) ([]readyPlugin, bool) {
	if t.plugins == nil || release < bakeRelease {
		return nil, true
	}
	var out []readyPlugin
	for _, w := range wanted {
		if !w.Enabled || !w.Pinned {
			continue
		}
		pulled, failure, done := t.plugins.puller.last(w)
		switch {
		case !done:
			return nil, false
		case failure == nil && bakes(pulled.config):
			out = append(out, readyPlugin{want: w, pulled: pulled})
		}
	}
	return out, true
}

// combination names the plugins baked into a template snapshot: each one's
// name and manifest digest, in order; empty for none.
func combination(baked []readyPlugin) string {
	names := make([]string, 0, len(baked))
	for _, r := range baked {
		name := r.want.Name + "@" + r.want.Digest.String()
		if r.want.Container != "" {
			name += "/" + r.want.Container
		}
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

// bakedRecords are the records of the plugins baked into a template snapshot,
// in the slots they hold.
func bakedRecords(baked []readyPlugin) []templatePlugin {
	var out []templatePlugin
	for _, r := range baked {
		tp := templatePlugin{Name: r.want.Name, Ref: r.want.Repository + "@" + r.want.Digest.String(), Layers: r.layers()}
		for _, b := range r.pulled.blobs {
			tp.Blobs = append(tp.Blobs, b.String())
		}
		out = append(out, tp)
	}
	return out
}

// bake attaches the layers of the plugins a template's VM bakes, in order, and
// has its guest merge them into their containers' roots, which starts their
// services. names holds the name in the Machine of each of the Pod's
// containers by its Kubernetes name, and main the main container's.
func bake(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string, baked []readyPlugin, names map[string]string, main string) error {
	if len(baked) == 0 {
		return nil
	}
	groups := map[string][]readyPlugin{}
	for _, r := range baked {
		for _, d := range r.layers() {
			if _, err := runtime.AttachLayer(ctx, &v1alpha2.AttachLayerRequest{MachineId: id, Digest: d}); err != nil {
				return runtimeError("attach the layer "+d+" of plugin "+r.want.Name+" to machine "+id, err)
			}
		}
		in, ok := names[cmp.Or(r.want.Container, main)]
		if !ok {
			return fmt.Errorf("plugin %s is baked into container %q, which the template's Pod has not", r.want.Name, cmp.Or(r.want.Container, main))
		}
		groups[in] = append(groups[in], r)
	}
	for _, in := range slices.Sorted(maps.Keys(groups)) {
		if _, err := runtime.ApplyPlugins(ctx, &v1alpha2.ApplyPluginsRequest{MachineId: id, Container: in, Plugins: guestPlugins(groups[in])}); err != nil {
			return runtimeError("apply the baked plugins to machine "+id, err)
		}
	}
	return nil
}

// present says whether the plugin cache holds every layer a template snapshot
// baked, which its restore attaches. The caller holds s.mu.
func (t *Templates) present(held *templateSnapshot) bool {
	for _, tp := range held.Plugins {
		for _, l := range tp.Layers {
			d, err := trust.ParseDigest(l)
			if err != nil || t.plugins == nil || !t.plugins.puller.cache.has(d) {
				return false
			}
		}
	}
	return true
}

// keepPresent pulls again each plugin a template snapshot baked whose layers
// left the cache, so the snapshot is restored again once they are back.
func (t *Templates) keepPresent(ctx context.Context) {
	if t.plugins == nil {
		return
	}
	s := t.shim
	s.mu.Lock()
	var missing []wantedPlugin
	for _, key := range slices.Sorted(maps.Keys(s.recs.Templates)) {
		held := s.recs.Templates[key]
		if t.present(held) {
			continue
		}
		for _, tp := range held.Plugins {
			w := wantedPlugin{Name: tp.Name, Ref: tp.Ref, Enabled: true}
			w.Repository, w.Digest, w.Pinned = splitRef(tp.Ref)
			if w.Pinned {
				missing = append(missing, w)
			}
		}
	}
	s.mu.Unlock()
	for _, w := range missing {
		t.plugins.puller.outcome(ctx, w)
	}
}

// asked counts an ask for key now and answers the asks of the last day.
func (t *Templates) asked(key string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.asks[key] = append(recentAsks(t.asks[key], now), now)
	return len(t.asks[key])
}

// asksOf answers the asks for key in the last day.
func (t *Templates) asksOf(key string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.asks[key] = recentAsks(t.asks[key], t.now())
	if len(t.asks[key]) == 0 {
		delete(t.asks, key)
	}
	return len(t.asks[key])
}

func recentAsks(asks []time.Time, now time.Time) []time.Time {
	return slices.DeleteFunc(asks, func(at time.Time) bool { return now.Sub(at) >= askWindow })
}

// parsePrebake reads a sandbox.garam.sh/prebake value: a JSON array of at most
// maxPrebakes combinations, each a non-empty JSON array of at most maxPlugins
// plugin names, each given once.
func parsePrebake(value string) ([][]string, error) {
	var combos [][]string
	dec := json.NewDecoder(strings.NewReader(value))
	if err := dec.Decode(&combos); err != nil {
		return nil, fmt.Errorf("not a JSON array of arrays of plugin names: %w", err)
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	if len(combos) > maxPrebakes {
		return nil, fmt.Errorf("%d combinations, over %d", len(combos), maxPrebakes)
	}
	for i, names := range combos {
		if len(names) == 0 || len(names) > maxPlugins {
			return nil, fmt.Errorf("combination %d names %d plugins, not 1 to %d", i, len(names), maxPlugins)
		}
		seen := map[string]bool{}
		for _, n := range names {
			if !pluginName.MatchString(n) || seen[n] {
				return nil, fmt.Errorf("combination %d: the name %q is not a plugin name given once", i, n)
			}
			seen[n] = true
		}
	}
	return combos, nil
}

// notePrebakes keeps each combination the template's sandbox.garam.sh/prebake
// lists, of entries of its sandbox.garam.sh/plugins, for a pass to queue once its
// plugins are pulled. job is the template's own, baking nothing.
func (t *Templates) notePrebakes(job templateJob, info *v1alpha2.GetRuntimeInfoResponse, annotations map[string]string) {
	value, ok := annotations[workspaceapi.AnnotationPrebake]
	if !ok || t.plugins == nil || info.GetRelease() < bakeRelease {
		return
	}
	combos, err := parsePrebake(value)
	if err != nil {
		t.log.Warn("the template's prebake is not read", "template", job.template, "annotation", workspaceapi.AnnotationPrebake, "error", err)
		return
	}
	list, err := parsePlugins(annotations[annotationPlugins])
	if err != nil {
		t.log.Warn("the template's prebake is not read: its plugin list is not", "template", job.template, "error", err)
		return
	}
	byName := map[string]wantedPlugin{}
	for _, w := range list {
		byName[w.Name] = w
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, names := range combos {
		var wanted []wantedPlugin
		for _, w := range list {
			if slices.Contains(names, w.Name) {
				w.Enabled = true
				wanted = append(wanted, w)
			}
		}
		if len(wanted) != len(names) {
			t.log.Warn("a prebaked combination names a plugin the template does not list", "template", job.template, "combination", names)
			continue
		}
		t.prebakes[job.key+"\x00"+strings.Join(names, ",")] = prebake{job: job, info: info, wanted: wanted}
	}
}

// resolvePrebakes queues each prebaked combination whose plugins are pulled,
// starting the pulls it waits for. A combination of no baked plugin is the
// template's own snapshot, and one with a plugin that failed is retried at
// the template's next create.
func (t *Templates) resolvePrebakes(ctx context.Context) {
	t.mu.Lock()
	waiting := maps.Clone(t.prebakes)
	t.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(waiting)) {
		pb := waiting[id]
		var baked []readyPlugin
		done, failed := true, false
		for _, w := range pb.wanted {
			pulled, failure, ok := t.plugins.puller.outcome(ctx, w)
			switch {
			case !ok:
				done = false
			case failure != nil:
				failed = true
			case bakes(pulled.config):
				baked = append(baked, readyPlugin{want: w, pulled: pulled})
			}
		}
		if !done {
			continue
		}
		t.mu.Lock()
		delete(t.prebakes, id)
		t.mu.Unlock()
		if failed || len(baked) == 0 {
			continue
		}
		job := pb.job
		job.baked = baked
		key, err := templateKey(job, pb.info)
		if err != nil {
			t.log.Warn("key a prebaked combination", "template", job.template, "error", err)
			continue
		}
		job.key = key
		t.shim.mu.Lock()
		_, held := t.shim.recs.Templates[key]
		t.shim.mu.Unlock()
		if !held {
			t.queue(job)
		}
	}
}

// snapshotSize answers the size the handler's micad lists for a snapshot, zero
// when it lists none.
func snapshotSize(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, id string) uint64 {
	list, err := runtime.ListSnapshots(ctx, &v1alpha2.ListSnapshotsRequest{})
	if err != nil {
		return 0
	}
	for _, snap := range list.GetSnapshots() {
		if snap.GetId() == id {
			return snap.GetSizeBytes()
		}
	}
	return 0
}

// keepWithinBudget deletes template snapshots while together they hold more
// than the disk budget, the least asked for in the last day first and, among
// those, the one used longest ago; a snapshot a container waits to be
// restored from is kept.
func (t *Templates) keepWithinBudget(ctx context.Context) {
	if t.budget == 0 {
		return
	}
	for {
		s := t.shim
		s.mu.Lock()
		var total uint64
		var keys []string
		for key, held := range s.recs.Templates {
			total += held.SizeBytes
			if !s.waitsOn(held.Snapshot) {
				keys = append(keys, key)
			}
		}
		s.mu.Unlock()
		if total <= t.budget || len(keys) == 0 {
			return
		}
		asks := map[string]int{}
		for _, key := range keys {
			asks[key] = t.asksOf(key)
		}
		s.mu.Lock()
		victim := slices.MinFunc(keys, func(a, b string) int {
			if c := asks[a] - asks[b]; c != 0 {
				return c
			}
			if c := s.recs.Templates[a].LastUsed.Compare(s.recs.Templates[b].LastUsed); c != 0 {
				return c
			}
			return strings.Compare(a, b)
		})
		held := s.recs.Templates[victim]
		s.mu.Unlock()
		if _, err := s.runtimes[held.Handler].DeleteSnapshot(ctx, &v1alpha2.DeleteSnapshotRequest{SnapshotId: held.Snapshot.ID, SnapshotDigest: held.Snapshot.Digest}); err != nil && v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			t.log.Warn("delete a template snapshot over the disk budget", "snapshot", held.Snapshot.ID, "error", err)
			return
		}
		s.mu.Lock()
		delete(s.recs.Templates, victim)
		err := s.save()
		s.mu.Unlock()
		t.log.Info("dropped a template snapshot over the disk budget", "template", held.Template, "snapshot", held.Snapshot.ID, "bytes", held.SizeBytes, "budget", t.budget, "asks", asks[victim])
		if err != nil {
			t.log.Warn("save the records", "error", err)
			return
		}
	}
}
