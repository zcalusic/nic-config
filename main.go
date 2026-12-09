// Copyright © 2022 Zlatko Čalušić
//
// Use of this source code is governed by an MIT-style license that can be found in the LICENSE file.

// Nic-config tunes all physical network interfaces in a Linux machine for best performance.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/safchain/ethtool"
)

const (
	sysClassNet = "/sys/class/net"

	usage = `Usage: nic-config [-h] [-version] [-n] [-max-ring N]

Raises the rx/tx ring parameters of all physical network interfaces to their maximum values.

  -h            show this help
  -version      show the version
  -n            show what would change, without changing it
  -max-ring N   raise rings only up to N, and lower rings above N to N (default 0: no limit)
`
)

// ringDevice is the part of ethtool that nic-config uses, so that tests can replace real NICs.
type ringDevice interface {
	GetRing(intf string) (ethtool.Ring, error)
	SetRing(intf string, ring ethtool.Ring) (ethtool.Ring, error)
	Close()
}

// dryRunDevice reads from the wrapped device, but never changes it.
type dryRunDevice struct {
	ringDevice
}

// SetRing pretends that the driver applied the request as is.
func (dryRunDevice) SetRing(_ string, ring ethtool.Ring) (ethtool.Ring, error) {
	return ring, nil
}

// ringSize returns the size for one ring: raised to its maximum, or with a limit (0 means none), to the smaller of the
// maximum and the limit, and lowered to the limit if it is above it.
func ringSize(current, maximum, limit uint32) uint32 {
	if limit == 0 {
		return max(current, maximum)
	}
	if current > limit {
		return limit
	}

	return max(current, min(maximum, limit))
}

// resizeRing sizes the rx/tx rings with ringSize, and reports whether that changed anything.
func resizeRing(ring ethtool.Ring, limit uint32) (ethtool.Ring, bool) {
	rx := ringSize(ring.RxPending, ring.RxMaxPending, limit)
	tx := ringSize(ring.TxPending, ring.TxMaxPending, limit)
	changed := rx != ring.RxPending || tx != ring.TxPending

	ring.RxPending = rx
	ring.TxPending = tx

	return ring, changed
}

func updateInterface(dev ringDevice, intf string, limit uint32, logger *log.Logger) error {
	ring, err := dev.GetRing(intf)
	if errors.Is(err, syscall.EOPNOTSUPP) {
		// The driver has no ring parameters to tune.
		return nil
	}
	if err != nil {
		return err
	}

	resized, changed := resizeRing(ring, limit)
	if !changed {
		return nil
	}

	applied, err := dev.SetRing(intf, resized)
	if err != nil {
		return err
	}

	logger.Printf("%s: rx %d -> %d | tx %d -> %d", intf, ring.RxPending, applied.RxPending, ring.TxPending, applied.TxPending)

	return nil
}

// isPhysical reports whether the entry at fullpath, under /sys/class/net, is a real network device.
func isPhysical(fullpath string) (bool, error) {
	fi, err := os.Lstat(fullpath)
	if err != nil {
		return false, err
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return false, nil
	}

	dev, err := os.Readlink(fullpath)
	if err != nil {
		return false, err
	}

	// Skip virtual devices.
	return !strings.HasPrefix(dev, "../../devices/virtual/"), nil
}

// tune tunes every physical interface listed under root, with ring sizes limited to limit (0 means no limit), carrying
// on after errors. It returns the exit status, 1 if anything failed.
func tune(root string, dev ringDevice, limit uint32, logger *log.Logger) int {
	devices, err := os.ReadDir(root)
	if err != nil {
		logger.Print(err)
		return 1
	}

	code := 0

	for _, link := range devices {
		intf := link.Name()

		physical, err := isPhysical(filepath.Join(root, intf))
		if err != nil {
			logger.Print(err)
			code = 1
			continue
		}
		if !physical {
			continue
		}

		if err := updateInterface(dev, intf, limit, logger); err != nil {
			logger.Printf("%s: %v", intf, err)
			code = 1
		}
	}

	return code
}

// run handles the command line args, and only opens the device if there is tuning to do. It returns the exit status.
func run(args []string, root string, open func() (ringDevice, error), stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("nic-config", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // messages are printed below
	version := flags.Bool("version", false, "")
	dryRun := flags.Bool("n", false, "")
	var maxRing uint32
	flags.Func("max-ring", "", func(s string) error {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return fmt.Errorf("want a number from 0 to %d", uint32(math.MaxUint32))
		}
		maxRing = uint32(n)

		return nil
	})

	err := flags.Parse(args)
	if err == nil && flags.NArg() > 0 {
		err = fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	switch {
	case errors.Is(err, flag.ErrHelp):
		_, _ = fmt.Fprint(stdout, usage)

		return 0
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "nic-config: %v\n%s", err, usage)

		return 2
	case *version:
		_, _ = fmt.Fprintf(stdout, "nic-config %s\n", Version)

		return 0
	}

	logger := log.New(stderr, "", 0)

	dev, err := open()
	if err != nil {
		logger.Print(err)
		return 1
	}
	defer dev.Close()

	if *dryRun {
		logger.SetPrefix("dry run: ")
		dev = dryRunDevice{dev}
	}

	return tune(root, dev, maxRing, logger)
}

func main() {
	open := func() (ringDevice, error) { return ethtool.NewEthtool() }

	os.Exit(run(os.Args[1:], sysClassNet, open, os.Stdout, os.Stderr))
}
