// Package command is mica's command line: micad's configuration on a packaged host, the host check,
// the image cache, the cluster upgrade commands, a computer's screen and workspace plugins.
package command

import (
	"fmt"
	"strings"

	"github.com/spf13/pflag"
)

// list is a flag that may be given more than once.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func (l *list) Type() string { return "value" }

func require(fs *pflag.FlagSet, names ...string) error {
	set := setFlags(fs)
	for _, n := range names {
		if !set[n] {
			return fmt.Errorf("--%s is required", n)
		}
	}
	return nil
}
