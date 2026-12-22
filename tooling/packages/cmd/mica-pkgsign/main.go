// Command mica-pkgsign signs the package files and SHA256SUMS of a release that make release wrote
// (ADR 0106), with the armored OpenPGP secret key in the environment variable PACKAGES_SIGNING_KEY
// and its passphrase, if it has one, in PACKAGES_SIGNING_PASSPHRASE, and checks every signature it
// made with the public key alone. -time is the release commit's time in Unix seconds, the earliest
// time a signature is dated at. Without a key it signs nothing: it says so for a pre-release (a tag
// with a "-") and fails for a release.
//
// Usage: mica-pkgsign -time <unix seconds> <dir> <tag>
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/garamsh/mica/tooling/packages/internal/sign"
)

func main() {
	at := flag.Int64("time", -1, "the release commit's time, in Unix seconds")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: mica-pkgsign -time <unix seconds> <dir> <tag>")
	}
	flag.Parse()
	if flag.NArg() != 2 || *at < 0 {
		flag.Usage()
		os.Exit(2)
	}
	r := sign.Release{
		Dir:        flag.Arg(0),
		Tag:        flag.Arg(1),
		Key:        os.Getenv("PACKAGES_SIGNING_KEY"),
		Passphrase: os.Getenv("PACKAGES_SIGNING_PASSPHRASE"),
		Time:       time.Unix(*at, 0),
	}
	res, err := r.Release()
	for _, l := range res.Lines {
		fmt.Println("sign:", l)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sign:", err)
		os.Exit(1)
	}
	if res.Signed {
		fmt.Println("sign: the key's fingerprint is", res.Fingerprint)
	}
}
