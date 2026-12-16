// Command mvm-pkgcheck checks the packages packaging/build.sh wrote for a release (ADR 0080) and
// prints one line for each it checked; <sluice tag> is the sluice release mvmd pins, which
// mvm-hostd depends on (ADR 0151). With -signed-by it checks instead the signatures of a signed
// release's files (ADR 0106) against the armored OpenPGP public key in the file it names, as a user
// checks a release they fetched: SHA256SUMS.asc, every file against SHA256SUMS, each .rpm's header
// signature and each Arch package's .sig.
//
// Usage: mvm-pkgcheck <dir> <tag> <sluice tag>
//
//	mvm-pkgcheck -signed-by <public key> <release dir>
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/garamsh/mvmd/tooling/packages/internal/check"
	"github.com/garamsh/mvmd/tooling/packages/internal/signature"
)

func main() {
	signedBy := flag.String("signed-by", "", "check the signatures of a release directory against this armored public key")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: mvm-pkgcheck <dir> <tag> <sluice tag>\n       mvm-pkgcheck -signed-by <public key> <release dir>")
	}
	flag.Parse()
	if *signedBy != "" {
		if flag.NArg() != 1 {
			flag.Usage()
			os.Exit(2)
		}
		key, err := os.ReadFile(*signedBy)
		if err != nil {
			fmt.Fprintln(os.Stderr, "packages:", err)
			os.Exit(1)
		}
		lines, err := signature.Release(flag.Arg(0), key)
		for _, l := range lines {
			fmt.Println("packages:", l)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "packages:", err)
			os.Exit(1)
		}
		fmt.Printf("packages: %d signature(s) checked, every one in %s, against %s\n", len(lines), flag.Arg(0), *signedBy)
		return
	}
	if flag.NArg() != 3 {
		flag.Usage()
		os.Exit(2)
	}
	lines, err := check.Dir(flag.Arg(0), flag.Arg(1), flag.Arg(2))
	for _, l := range lines {
		fmt.Println("packages:", l)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "packages:", err)
		os.Exit(1)
	}
	fmt.Printf("packages: %d package(s) checked, every .deb, .rpm and Arch package of %s in %s\n", len(lines), flag.Arg(1), flag.Arg(0))
}
