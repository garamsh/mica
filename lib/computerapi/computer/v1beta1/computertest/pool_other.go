//go:build !linux

package computertest

import "github.com/stretchr/testify/require"

func checkSealed(s *suite) { require.Fail(s, "a pool's seals are looked at on Linux only") }
