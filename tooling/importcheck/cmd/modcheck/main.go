// Command modcheck fails when two modules of go.work require one dependency at different versions,
// when a go.mod's go directive is not go.work's, or when a module other repositories require, named
// by -published, requires a module of the workspace at the placeholder version
// (docs/architecture/naru/structure.md). `make lint-modules` runs it. With -fix it first raises
// every module to the highest version of each shared dependency and tidies them all, which
// `make deps-sync` runs.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/garamsh/mica/tooling/importcheck/internal/modcheck"
)

func main() {
	root := flag.String("root", ".", "the repository root")
	var published []string
	flag.Func("published", "the folder of a module other repositories require, relative to the root; repeatable", func(v string) error {
		published = append(published, v)
		return nil
	})
	fix := flag.Bool("fix", false, "raise every module to the highest version of each shared dependency and tidy them all, then check")
	flag.Parse()
	if *fix {
		if err := align(*root, published); err != nil {
			fmt.Fprintln(os.Stderr, "modcheck:", err)
			os.Exit(1)
		}
	}
	res, err := modcheck.Check(*root, published...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "modcheck:", err)
		os.Exit(1)
	}
	fmt.Printf("modcheck: compared %d dependenc(ies) required by %d module(s) of %s/go.work\n", res.Dependencies, res.Modules, *root)
	for _, s := range res.Skews {
		fmt.Fprintln(os.Stderr, "modcheck:", s)
	}
	for _, d := range res.WrongGo {
		fmt.Fprintf(os.Stderr, "modcheck: %s/go.mod has a go directive other than go.work's\n", d)
	}
	for _, u := range res.Unresolvable {
		fmt.Fprintln(os.Stderr, "modcheck:", u)
	}
	if len(res.Skews)+len(res.WrongGo)+len(res.Unresolvable) > 0 {
		os.Exit(1)
	}
}
