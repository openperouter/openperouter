// SPDX-License-Identifier:Apache-2.0

//go:build runasroot

package pci

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

const (
	testPFName          = "pfprimary0"
	testPFAltName       = "trunkpf"
	testPFLongAltName   = "trunkpf-alternative-name"
	testEmulatedPCIAddr = "0000:09:00.0"
)

func TestPCIAddressForVF(t *testing.T) {
	tests := []struct {
		name     string
		pfName   string
		vfIndex  int
		emulated string
		want     string
		wantErr  string
	}{
		{
			name:    "VF by primary name",
			pfName:  testPFName,
			vfIndex: 1,
			want:    testPCIAddress,
		},
		{
			name:    "VF by alternative name",
			pfName:  testPFAltName,
			vfIndex: 1,
			want:    testPCIAddress,
		},
		{
			name:    "VF by long alternative name",
			pfName:  testPFLongAltName,
			vfIndex: 1,
			want:    testPCIAddress,
		},
		{
			name:    "PF not found",
			pfName:  "missingpf",
			vfIndex: 1,
			wantErr: `failed to find PF "missingpf": Link not found`,
		},
		{
			name:    "VF index out of range",
			pfName:  testPFAltName,
			vfIndex: 7,
			wantErr: `failed to resolve VF 7 of PF "pfprimary0" to PCI address`,
		},
		{
			name:    "target is not a PCI address",
			pfName:  testPFName,
			vfIndex: 2,
			wantErr: `resolved VF symlink target "not-pci" for VF 2 of "pfprimary0" does not look like a PCI address`,
		},
		{
			name:     "emulated VF by primary name",
			pfName:   testPFName,
			vfIndex:  1,
			emulated: "true",
			want:     testEmulatedPCIAddr,
		},
		{
			name:     "emulated VF by alternative name",
			pfName:   testPFLongAltName,
			vfIndex:  1,
			emulated: "true",
			want:     testEmulatedPCIAddr,
		},
		{
			name:     "emulated VF missing",
			pfName:   testPFAltName,
			vfIndex:  2,
			emulated: "true",
			wantErr:  `failed to resolve netlink device "pfprimary0v2" to PCI address`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Not parallel: t.Setenv sets the knob for the whole process.
			t.Setenv(emulatedVFsEnv, tt.emulated)
			defer inPCITestNetns(t)()
			sysfs := setupVFTestDevices(t)

			got, err := sysfs.PCIAddressForVF(tt.pfName, tt.vfIndex)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// setupVFTestDevices creates a dummy PF with alternative names and a sysfs
// tree where its virtfn1 resolves to testPCIAddress, its virtfn2 does not
// point to a PCI address, and the netdev emulating VF 1 is a virtio-net NIC on
// testEmulatedPCIAddr.
func setupVFTestDevices(t *testing.T) Sysfs {
	t.Helper()

	pf := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: testPFName}}
	require.NoError(t, netlink.LinkAdd(pf))
	require.NoError(t, netlink.LinkAddAltName(pf, testPFAltName))
	require.NoError(t, netlink.LinkAddAltName(pf, testPFLongAltName))

	sysfs := Sysfs{Root: t.TempDir()}
	deviceDir := filepath.Join(sysfs.Root, "class", "net", testPFName, "device")
	require.NoError(t, os.MkdirAll(deviceDir, 0o755))
	require.NoError(t, os.Symlink("../"+testPCIAddress, filepath.Join(deviceDir, "virtfn1")))
	require.NoError(t, os.Symlink("../not-pci", filepath.Join(deviceDir, "virtfn2")))

	vfNetDir := filepath.Join(sysfs.Root, "class", "net", emulatedVFName(testPFName, 1))
	require.NoError(t, os.MkdirAll(vfNetDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(sysfs.Root, "devices", testEmulatedPCIAddr, "virtio0"), 0o755))
	require.NoError(t, os.Symlink("../../../devices/"+testEmulatedPCIAddr+"/virtio0", filepath.Join(vfNetDir, "device")))
	return sysfs
}

func inPCITestNetns(t *testing.T) func() {
	t.Helper()

	runtime.LockOSThread()
	original, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	isolated, err := netns.New()
	if err != nil {
		assert.NoError(t, original.Close())
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	return func() {
		assert.NoError(t, netns.Set(original))
		assert.NoError(t, isolated.Close())
		assert.NoError(t, original.Close())
		runtime.UnlockOSThread()
	}
}
