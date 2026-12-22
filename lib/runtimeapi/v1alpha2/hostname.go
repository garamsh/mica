package v1alpha2

import (
	"errors"
	"fmt"
)

// CheckHostname reports why a hostname RestoreMachineRequest names is not a DNS label of 1 to 63
// lower-case letters, digits and hyphens that neither starts nor ends with a hyphen (RA-171).
func CheckHostname(hostname string) error {
	if hostname == "" || len(hostname) > 63 {
		return fmt.Errorf("%d bytes, not 1 to 63", len(hostname))
	}
	if hostname[0] == '-' || hostname[len(hostname)-1] == '-' {
		return errors.New("starts or ends with a hyphen")
	}
	for _, c := range hostname {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return fmt.Errorf("holds %q, not a lower-case letter, a digit or a hyphen", c)
		}
	}
	return nil
}
