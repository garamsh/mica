package modcheck

import "golang.org/x/mod/semver"

// Upgrades returns, for each folder that requires a skewed dependency below the highest version any
// module requires it at, the go get arguments that raise it there. The arguments of a folder follow
// the order of skews.
func Upgrades(skews []Skew) map[string][]string {
	out := map[string][]string{}
	for _, s := range skews {
		highest := ""
		for v := range s.Modules {
			if highest == "" || semver.Compare(v, highest) > 0 {
				highest = v
			}
		}
		for v, dirs := range s.Modules {
			if v == highest {
				continue
			}
			for _, dir := range dirs {
				out[dir] = append(out[dir], s.Path+"@"+highest)
			}
		}
	}
	return out
}
