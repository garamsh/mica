// Package plugin is the format of a workspace plugin, an extension layer published as an OCI
// artifact (ADR 0122 item 1): its artifact and media types, its config blob's Go type and the JSON
// schema of that blob, config.schema.json. mica plugin build writes it and the node agent reads
// it (ADR 0152).
//
// A default plugin, one of those every release publishes (ADR 0122 item 14), is at the repository
// <prefix>/<Feature id>, such as registry.garam.sh/mica/plugins/node, under the tag Tag names
// (ADR 0182). The prefix is the same for every release: DefaultRepositoryPrefix, which the
// release's setting PLUGIN_PREFIX replaces. A caller listing the defaults takes the prefix as
// configuration and builds each repository with Repository.
package plugin

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// DefaultRepositoryPrefix is the registry and path every release publishes the default plugins
// under: the release's IMAGE_PREFIX, registry.garam.sh/mica, and plugins (ADR 0182).
const DefaultRepositoryPrefix = "registry.garam.sh/mica/plugins"

// Repository is the repository of the Feature featureID under prefix: <prefix>/<featureID>, a
// trailing / of prefix dropped.
func Repository(prefix, featureID string) string {
	return strings.TrimRight(prefix, "/") + "/" + featureID
}

// The media types of a plugin artifact.
const (
	// ArtifactType is the manifest's artifactType.
	ArtifactType = "application/vnd.garam.mica.plugin.v1"
	// MediaTypeConfig is the config blob, a Config as JSON.
	MediaTypeConfig = "application/vnd.garam.mica.plugin.config.v1+json"
	// MediaTypeUsrLayer is the one EROFS holding the plugin's usr/ and opt/.
	MediaTypeUsrLayer = "application/vnd.garam.mica.plugin.usr.erofs"
	// MediaTypeEtcLayer is the EROFS holding the plugin's etc/, at most one and absent when the
	// plugin writes nothing there and adds no environment.
	MediaTypeEtcLayer = "application/vnd.garam.mica.plugin.etc.erofs"
)

// Schema is the JSON schema of the config blob.
//
//go:embed config.schema.json
var Schema []byte

// Config is the config blob: what the plugin is, the base it was built for, and what it adds and
// needs.
type Config struct {
	// Name and Version are the plugin's, the source Feature's id and version.
	Name    string `json:"name"`
	Version string `json:"version"`
	// Base is the base the layers were built on; a workspace of another base refuses the plugin.
	Base Base `json:"base"`
	// Env is the environment the plugin adds, the Features' containerEnv merged in install order;
	// the etc layer carries it as a file of /etc/profile.d too.
	Env map[string]string `json:"env,omitempty"`
	// Drivers are the devices the plugin has a driver of, a list of Declaration of the Driver contract
	// (docs/architecture/device-driver.md §The declaration), whose Go type, schema and checks are
	// lib/computerapi/driver/v1alpha1's.
	Drivers json.RawMessage `json:"drivers,omitempty"`
	// Services are the command lines of the services the Guest Agent starts while the plugin is on. One
	// that a driver's declaration names runs only while the driver's device is on.
	Services []string `json:"services,omitempty"`
	// Restart is what the Guest Agent does with a service that ends, by the service's name as
	// NameServices gives it. A service that is not here is started again always when it is a driver's,
	// and otherwise not. A node of a release before this field starts none again.
	Restart map[string]RestartPolicy `json:"restart,omitempty"`
	// Listens are the addresses the services listen on once they answer, each tcp:<port>, on any of
	// the guest's addresses, or unix:<path>, as the service binds it. A template snapshot that bakes
	// the plugin is taken once all of them listen; a plugin that names none is not waited for
	// (ADR 0208).
	Listens []string `json:"listens,omitempty"`
	// Engine says that the plugin is an agent engine, which a person may sign in to. A workspace that has
	// one is marked, and no copy is made of it (ADR 0256).
	Engine bool `json:"engine,omitempty"`
	// Requires is the hardware the plugin needs, which only a restart adds (ADR 0122 item 6).
	Requires Requirements `json:"requires"`
	// Feature is the Feature the plugin was built from.
	Feature Feature `json:"feature"`
	// Installed is every Feature the build installed, in install order: the dependsOn closure of
	// Feature, ordered by dependsOn and installsAfter, and Feature last.
	Installed []Feature `json:"installed"`
}

// RestartPolicy says whether a service that ended is started again. The names and what they mean are
// Docker's.
type RestartPolicy string

// The policies.
const (
	RestartNo        RestartPolicy = "no"
	RestartOnFailure RestartPolicy = "on-failure"
	RestartAlways    RestartPolicy = "always"
)

// Known says whether p is one of the policies above.
func (p RestartPolicy) Known() bool {
	return p == RestartNo || p == RestartOnFailure || p == RestartAlways
}

// Service is a service of a plugin as the guest is given it.
type Service struct {
	Name string
	Argv []string
	// Restart is the service's policy, which Config.GuestServices sets and NameServices leaves empty.
	Restart RestartPolicy
}

var serviceName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,63}$`)

// NameServices names each of Config.Services by its program's base name, or service-<n>, its place in
// the list from 0, where that is not a name the guest takes or is taken. An empty command line is left
// out.
func NameServices(services []string) []Service {
	out := make([]Service, 0, len(services))
	taken := map[string]bool{}
	for i, s := range services {
		argv := strings.Fields(s)
		if len(argv) == 0 {
			continue
		}
		name := path.Base(argv[0])
		if !serviceName.MatchString(name) || taken[name] {
			name = fmt.Sprintf("service-%d", i)
		}
		taken[name] = true
		out = append(out, Service{Name: name, Argv: argv})
	}
	return out
}

// GuestServices are the services of c, each with its restart policy. A policy that is not known is
// taken as no, and unknown says so of each, for whoever reads the plugin's status: a plugin may be of a
// later release than the node.
func (c Config) GuestServices() (services []Service, unknown []string) {
	var drivers []struct {
		Service string `json:"service"`
	}
	// A list that does not parse names no driver; what refuses it is the Driver contract's check.
	_ = json.Unmarshal(c.Drivers, &drivers)
	policies := map[string]RestartPolicy{}
	for _, d := range drivers {
		policies[d.Service] = RestartAlways
	}
	maps.Copy(policies, c.Restart)
	services = NameServices(c.Services)
	for i := range services {
		s := &services[i]
		s.Restart = cmp.Or(policies[s.Name], RestartNo)
		if !s.Restart.Known() {
			unknown = append(unknown, fmt.Sprintf("service %s is not started again when it ends: the restart policy %q is not known", s.Name, s.Restart))
			s.Restart = RestartNo
		}
	}
	return services, unknown
}

var listenAddress = regexp.MustCompile(`^(?:tcp:([1-9][0-9]{0,4})|unix:/\S+)$`)

// ValidListen says whether address is one Config.Listens may hold: tcp:<port>, the port 1 to
// 65535, or unix:<absolute path>, the path without white space.
func ValidListen(address string) bool {
	m := listenAddress.FindStringSubmatch(address)
	if m == nil {
		return false
	}
	if m[1] == "" {
		return true
	}
	_, err := strconv.ParseUint(m[1], 10, 16)
	return err == nil
}

// Base names a base image by its os-release and architecture.
type Base struct {
	// OSID and OSVersionID are os-release's ID and VERSION_ID.
	OSID        string `json:"osID"`
	OSVersionID string `json:"osVersionID"`
	// Architecture is the OCI name of the architecture: amd64 or arm64.
	Architecture string `json:"architecture"`
	// Image is the base image the build ran on, repository@sha256:<digest>.
	Image string `json:"image"`
}

// Requirements is the hardware a plugin needs beyond what a workspace boots with.
type Requirements struct {
	NestedVirtualization bool `json:"nestedVirtualization,omitempty"`
	GPU                  bool `json:"gpu,omitempty"`
	// MemoryBytes is the least memory the workspace needs, 0 for none.
	MemoryBytes uint64 `json:"memoryBytes,omitempty"`
}

// Feature is a devcontainer Feature as the build used it.
type Feature struct {
	// ID and Version are devcontainer-feature.json's.
	ID      string `json:"id"`
	Version string `json:"version"`
	// Ref is where it came from: an OCI reference, or a directory's path for a local Feature.
	Ref string `json:"ref"`
	// Digest is the manifest digest of an OCI Feature, empty for a local one.
	Digest string `json:"digest,omitempty"`
	// Options are the option values the install ran with, defaults filled in.
	Options map[string]string `json:"options,omitempty"`
	// OptionSchema is devcontainer-feature.json's options, as written.
	OptionSchema map[string]any `json:"optionSchema,omitempty"`
	// DependsOn and InstallsAfter are devcontainer-feature.json's, as written.
	DependsOn     map[string]map[string]any `json:"dependsOn,omitempty"`
	InstallsAfter []string                  `json:"installsAfter,omitempty"`
}

var (
	tagPart = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
	tagHead = regexp.MustCompile(`^[.-]+`)
)

// Tag is the OCI tag a plugin built for base is published under:
// <version>-<os ID>-<VERSION_ID>-<architecture>, so one Feature version on several bases is one
// tag each (ADR 0122 item 5).
func Tag(version string, base Base) string {
	t := fmt.Sprintf("%s-%s-%s-%s", version, base.OSID, base.OSVersionID, base.Architecture)
	t = tagHead.ReplaceAllString(tagPart.ReplaceAllString(t, "_"), "")
	if len(t) > 128 {
		t = t[:128]
	}
	return t
}
