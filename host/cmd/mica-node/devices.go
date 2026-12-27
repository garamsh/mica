package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net"
	"path/filepath"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/confine"
	"github.com/garamsh/mica/host/internal/node"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
)

// deviceFlags are the flags of the devices that plugins have drivers of.
type deviceFlags struct{ reader, cgroup, users, memory, readers *string }

func addDeviceFlags(f *flag.FlagSet) deviceFlags {
	return deviceFlags{
		reader:  f.String("device-reader", "", "the program mica-device-reader, statically linked and alone in a directory only root writes, which reads what the devices of a VM send, in a confined process for each VM that has any on; empty turns on no device"),
		cgroup:  f.String("device-reader-cgroup", "", "the directory in the cgroup v2 hierarchy for those processes, which nothing else uses: what runs there is ended at the start; required with --device-reader"),
		users:   f.String("device-reader-users", "", "first:count, the user numbers those processes run as, each as another one, which nothing else on the node runs as; the count is the most VMs with devices on; required with --device-reader"),
		memory:  f.String("device-memory-limit", "64Mi", "the most shared memory, as a Kubernetes quantity, the devices of a VM may declare; a device above it is not turned on"),
		readers: f.String("device-readers-memory-limit", "4Gi", "the most memory, as a Kubernetes quantity, those processes have together, outside every Pod; above it the kernel ends the largest, whose devices are opened again"),
	}
}

// deviceConfig is what the flags say.
type deviceConfig struct {
	confine.Config
	memoryBytes uint64
}

// config reads the flags. It answers false when no device is to be turned on.
func (f deviceFlags) config() (deviceConfig, bool, error) {
	if *f.reader == "" {
		if *f.cgroup != "" || *f.users != "" {
			return deviceConfig{}, false, errors.New("--device-reader-cgroup and --device-reader-users are of --device-reader, which is not given")
		}
		return deviceConfig{}, false, nil
	}
	if !filepath.IsAbs(*f.cgroup) {
		return deviceConfig{}, false, fmt.Errorf("--device-reader-cgroup %q is not an absolute path", *f.cgroup)
	}
	first, count, _ := strings.Cut(*f.users, ":")
	from, err := strconv.ParseUint(first, 10, 32)
	of, err2 := strconv.ParseUint(count, 10, 32)
	if err != nil || err2 != nil || from == 0 || of == 0 || from+of > math.MaxUint32 {
		return deviceConfig{}, false, fmt.Errorf("--device-reader-users %q is not first:count, both above 0", *f.users)
	}
	m, err := resource.ParseQuantity(*f.memory)
	if err != nil || m.Sign() <= 0 {
		return deviceConfig{}, false, fmt.Errorf("--device-memory-limit %q is not a quantity above 0", *f.memory)
	}
	all, err := resource.ParseQuantity(*f.readers)
	if err != nil || all.Sign() <= 0 {
		return deviceConfig{}, false, fmt.Errorf("--device-readers-memory-limit %q is not a quantity above 0", *f.readers)
	}
	// So that one VM's process meets its own limit before that of all.
	if one := computer.MemoryLimit(uint64(m.Value()) / driverv1alpha1.MinSlots); uint64(all.Value()) < one {
		return deviceConfig{}, false, fmt.Errorf("--device-readers-memory-limit %s is below %d bytes, what the process of one VM may take with --device-memory-limit %s", *f.readers, one, *f.memory)
	}
	return deviceConfig{
		Config:      confine.Config{Program: *f.reader, Cgroup: *f.cgroup, MemoryBytes: uint64(all.Value()), Users: confine.Users{First: uint32(from), Count: uint32(of)}},
		memoryBytes: uint64(m.Value()),
	}, true, nil
}

// newComputers answers the Computers of shim's VMs and what ends them.
func newComputers(shim *node.Shim, cfg deviceConfig, runtimes handlerSockets, log *slog.Logger) (*node.Computers, func(), error) {
	starter, err := confine.New(cfg.Config)
	if err != nil {
		return nil, nil, fmt.Errorf("--device-reader: %w", err)
	}
	computers := node.NewComputers(shim, node.ComputerOptions{
		Start: func(name string, memoryBytes uint64) (net.Conn, computer.Process, error) {
			p, err := starter.Start(name, memoryBytes)
			if err != nil {
				return nil, nil, err
			}
			defer p.Conn.Close()
			conn, err := net.FileConn(p.Conn)
			if err != nil {
				p.Kill()
				return nil, nil, fmt.Errorf("the connection to the process: %w", err)
			}
			return conn, p, nil
		},
		MemoryBytes: cfg.memoryBytes,
		Sockets:     runtimes,
	}, log)
	return computers, func() {
		computers.Close()
		starter.Close()
	}, nil
}
