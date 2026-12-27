package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/garamsh/mica/daemon/internal/ociregistry"
)

// validate checks the keys of the section that need no file.
func (r RegistryConfig) validate() error {
	if r.CredentialsFile == "" && len(r.CredentialHelpers) == 0 && r.CAFile == "" && len(r.Mirrors) == 0 && r.LayerDirectory == "" {
		return errors.New("the registry section sets none of registry.credentials_file, registry.credential_helpers, registry.ca_file, registry.mirrors and registry.layer_directory")
	}
	for registry, mirrors := range r.Mirrors {
		if registry == "" || strings.Contains(registry, "/") || len(mirrors) == 0 {
			return fmt.Errorf("registry.mirrors: the entry of %q needs a registry host and at least one mirror", registry)
		}
		for _, raw := range mirrors {
			if _, err := ociregistry.ParseMirror(raw); err != nil {
				return fmt.Errorf("registry.mirrors: %q: %w", registry, err)
			}
		}
	}
	if r.LayerDirectory != "" && !filepath.IsAbs(r.LayerDirectory) {
		return fmt.Errorf("registry.layer_directory %q is not an absolute path", r.LayerDirectory)
	}
	if len(r.LayerDirectoryRegistries) > 0 && r.LayerDirectory == "" {
		return errors.New("registry.layer_directory_registries is set without registry.layer_directory")
	}
	for _, registry := range r.LayerDirectoryRegistries {
		if registry == "" || strings.Contains(registry, "/") {
			return fmt.Errorf("registry.layer_directory_registries: %q is not a registry host", registry)
		}
	}
	if r.CredentialsFile != "" && !filepath.IsAbs(r.CredentialsFile) {
		return fmt.Errorf("registry.credentials_file %q is not an absolute path", r.CredentialsFile)
	}
	if r.CAFile != "" && !filepath.IsAbs(r.CAFile) {
		return fmt.Errorf("registry.ca_file %q is not an absolute path", r.CAFile)
	}
	for registry, name := range r.CredentialHelpers {
		if registry == "" || name == "" || strings.ContainsAny(name, "/\x00") {
			return fmt.Errorf("registry.credential_helpers: the entry of %q needs a registry and a helper name with no slash", registry)
		}
	}
	return nil
}

// sources is what the Registry adapter resolves the credentials and the CA
// from.
func (r RegistryConfig) sources() ociregistry.Sources {
	return ociregistry.Sources{CredentialsFile: r.CredentialsFile, CredentialHelpers: r.CredentialHelpers, CAFile: r.CAFile, Mirrors: r.Mirrors, LayerDirectory: r.LayerDirectory, LayerDirectoryRegistries: r.LayerDirectoryRegistries}
}
