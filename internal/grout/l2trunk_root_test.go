// SPDX-License-Identifier:Apache-2.0

//go:build runasroot

package grout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/openperouter/openperouter/internal/grout/devicestate"
	"github.com/openperouter/openperouter/internal/hostnetwork"
	"github.com/openperouter/openperouter/internal/pci"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

func TestSetupL2Trunk(t *testing.T) {
	newAccelTestNS(t)
	sysfs := newFakeSysfs(t, testPCIAddr, "iavf")
	sysfs.addDriver(pci.DriverVFIOPCI)
	addTestPF(t, "pf0")
	t.Cleanup(func() { deleteTestPF(t, "pf0") })
	sysfs.addVFLink("pf0", 1)
	addHostDummy(t, accelCIDR)
	sysfs.addNetDevice(accelIface)
	sysfs.Probe = func(pciAddr string) error {
		if err := os.Remove(sysfs.devicePath("driver")); !errors.Is(err, os.ErrNotExist) {
			require.NoError(t, err)
		}
		deleteHostDummy(t)
		return sysfs.probe(pciAddr)
	}
	wantState, err := retrieveDeviceState(accelIface, PortModeAccelerated, sysfs.Sysfs)
	require.NoError(t, err)
	commands := recordGroutCommands(t)

	params := hostnetwork.SRIOVTrunkParams{
		L2TrunkParams: hostnetwork.L2TrunkParams{Name: "workloads", TargetNS: accelTestNSPath},
		PFName:        "pf0",
		VFIndex:       1,
	}
	store := devicestate.Store{Dir: t.TempDir()}
	require.NoError(t, SetupL2Trunk(context.Background(), NewClient("sock"), params, store, sysfs.Sysfs))

	portName := GroutPortNameForTrunk(params)
	wantState.DeviceID = portName
	saved, err := store.Load(portName)
	require.NoError(t, err)
	require.Equal(t, wantState, saved)
	require.Equal(t, []string{
		"interface show name " + portName,
		"interface add port " + portName + " devargs " + testPCIAddr + " mtu " + strconv.Itoa(wantState.MTU) + " down",
		"interface set port " + portName + " up",
	}, *commands)
}

func TestEnsureTrunkDeviceState(t *testing.T) {
	const pciAddr = "0000:03:00.2"
	const portName = "enp1s002"
	kernel := devicestate.State{
		DeviceID:       portName,
		InterfaceName:  "enp1s0v2",
		PCIAddress:     pciAddr,
		OriginalDriver: "iavf",
		Addresses:      []string{"192.0.2.2/24"},
		AddrGenMode:    "1",
		AcceptRA:       "2",
		MTU:            9000,
	}
	bifurcated := kernel
	bifurcated.OriginalDriver = pci.DriverMlx5Core

	sriov := hostnetwork.SRIOVTrunkParams{PFName: "enp1s0", VFIndex: 2}

	tests := []struct {
		name    string
		saved   *devicestate.State
		driver  string
		want    devicestate.State
		wantErr string
	}{
		{
			name:   "reuses the state after the kernel netdev disappears",
			saved:  &kernel,
			driver: pci.DriverVFIOPCI,
			want:   kernel,
		},
		{
			name:   "reuses a bifurcated VF state after its netdev moves",
			saved:  &bifurcated,
			driver: pci.DriverMlx5Core,
			want:   bifurcated,
		},
		{
			name:    "rejects a VF bound to vfio-pci with no saved state",
			driver:  pci.DriverVFIOPCI,
			wantErr: "no kernel net device found for PCI device " + pciAddr,
		},
	}
	unrelated := devicestate.State{
		DeviceID:       "enp1s001",
		InterfaceName:  "enp1s0v1",
		PCIAddress:     "0000:03:00.1",
		OriginalDriver: "iavf",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer inProbeNetns(t)()
			addTestPF(t, sriov.PFName)
			store := devicestate.Store{Dir: t.TempDir()}
			require.NoError(t, store.Save(unrelated.DeviceID, unrelated))
			if tt.saved != nil {
				require.NoError(t, store.Save(portName, *tt.saved))
			}
			sysfs := newFakeSysfs(t, pciAddr, tt.driver)
			sysfs.addVFLink(sriov.PFName, int(sriov.VFIndex))
			if tt.wantErr != "" {
				_, err := ensureTrunkDeviceState(portName, sriov, store, sysfs.Sysfs)
				require.ErrorContains(t, err, tt.wantErr)
				states, err := store.List()
				require.NoError(t, err)
				require.Equal(t, []devicestate.State{unrelated}, states)
				return
			}
			// The state is captured once and reused on the next pass.
			for range 2 {
				got, err := ensureTrunkDeviceState(portName, sriov, store, sysfs.Sysfs)
				require.NoError(t, err)
				require.Equal(t, tt.want, got)

				states, err := store.List()
				require.NoError(t, err)
				require.ElementsMatch(t, []devicestate.State{unrelated, tt.want}, states)
			}
		})
	}
}

// recordGroutCommands replaces grcli with a fake that records the commands
// and reports every interface as missing.
func recordGroutCommands(t *testing.T) *[]string {
	t.Helper()
	original := execCmd
	t.Cleanup(func() { execCmd = original })
	commands := &[]string{}
	execCmd = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		cmd := strings.Join(args[4:], " ")
		*commands = append(*commands, cmd)
		if strings.HasPrefix(cmd, "interface show ") {
			return []byte(interfaceNotFoundOutput), os.ErrNotExist
		}
		return nil, nil
	}
	return commands
}

func addTestPF(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}))
}

func deleteTestPF(t *testing.T, name string) {
	t.Helper()
	link, err := netlink.LinkByName(name)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkDel(link))
}

// addVFLink points the PF's virtfn symlink of the given VF index at the
// device, as the kernel does for SR-IOV VFs.
func (s *fakeSysfs) addVFLink(pfName string, vfIndex int) {
	s.t.Helper()
	dir := filepath.Join(s.Root, "class", "net", pfName, "device")
	s.mkdir(dir)
	if err := os.Symlink("../"+s.pciAddr, filepath.Join(dir, fmt.Sprintf("virtfn%d", vfIndex))); err != nil {
		s.t.Fatal(err)
	}
}
