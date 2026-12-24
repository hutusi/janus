//go:build !unix && !windows

package engine

import "os/exec"

// processGroup does nothing on platforms that are neither unix nor Windows (both
// of which have their own implementation). This stub only keeps cross-compilation
// green for any other GOOS.
type processGroup struct{}

func newProcessGroup() (*processGroup, error) { return &processGroup{}, nil }
func (*processGroup) adopt(*exec.Cmd)         {}
func (*processGroup) end()                    {}
