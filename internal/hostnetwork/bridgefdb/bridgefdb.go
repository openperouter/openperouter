// SPDX-License-Identifier:Apache-2.0

// Package bridgefdb caches bridge FDB entries for one reconcile pass and keeps
// them in sync as local gateway entries are installed or removed.
package bridgefdb

import (
	"bytes"
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Set caches the FDB entries of every bridge touched during one reconcile pass.
// A zero Set is ready to use.
type Set struct {
	byBridge map[int]*Cache
}

// Ensure installs mac as a permanent local FDB entry for vid on bridge unless it
// is already present.
func (s *Set) Ensure(bridge *netlink.Bridge, vid uint16, mac net.HardwareAddr) error {
	cache, err := s.ForBridge(bridge)
	if err != nil {
		return err
	}
	return cache.Ensure(vid, mac)
}

// Remove deletes the permanent local FDB entry installed for mac on bridge,
// leaving dynamic entries for the same MAC alone.
func (s *Set) Remove(bridge *netlink.Bridge, vid uint16, mac net.HardwareAddr) error {
	cache, err := s.ForBridge(bridge)
	if err != nil {
		return err
	}
	return cache.Remove(vid, mac)
}

// ForBridge returns bridge's cached FDB, reading it on first use.
func (s *Set) ForBridge(bridge *netlink.Bridge) (*Cache, error) {
	if cache, ok := s.byBridge[bridge.Index]; ok {
		return cache, nil
	}
	cache, err := New(bridge)
	if err != nil {
		return nil, err
	}
	if s.byBridge == nil {
		s.byBridge = map[int]*Cache{}
	}
	s.byBridge[bridge.Index] = cache
	return cache, nil
}

// Cache is a bridge's FDB entries as read at the start of a pass.
type Cache struct {
	bridgeIndex int
	bridgeName  string
	entries     []netlink.Neigh
}

// New reads bridge's FDB entries.
func New(bridge *netlink.Bridge) (*Cache, error) {
	entries, err := netlink.NeighList(bridge.Index, unix.AF_BRIDGE)
	if err != nil {
		return nil, fmt.Errorf("listing FDB entries on %s: %w", bridge.Name, err)
	}
	return &Cache{bridgeIndex: bridge.Index, bridgeName: bridge.Name, entries: entries}, nil
}

// Ensure installs mac as a permanent local FDB entry for vid unless it is
// already present.
func (c *Cache) Ensure(vid uint16, mac net.HardwareAddr) error {
	for _, entry := range c.entries {
		if entry.Vlan == int(vid) && bytes.Equal(entry.HardwareAddr, mac) &&
			entry.State&netlink.NUD_PERMANENT != 0 {
			return nil
		}
	}
	fdb := netlink.Neigh{
		LinkIndex:    c.bridgeIndex,
		Family:       unix.AF_BRIDGE,
		HardwareAddr: mac,
		Vlan:         int(vid),
		State:        netlink.NUD_PERMANENT,
		Flags:        netlink.NTF_SELF,
	}
	if err := netlink.NeighSet(&fdb); err != nil {
		return fmt.Errorf("installing local gateway FDB entry on %s: %w", c.bridgeName, err)
	}
	c.entries = append(c.entries, fdb)
	return nil
}

// Remove deletes the permanent local FDB entry installed for mac, leaving
// dynamic entries for the same MAC alone.
func (c *Cache) Remove(vid uint16, mac net.HardwareAddr) error {
	remaining := make([]netlink.Neigh, 0, len(c.entries))
	for _, entry := range c.entries {
		if entry.Vlan != int(vid) || !bytes.Equal(entry.HardwareAddr, mac) ||
			entry.State&netlink.NUD_PERMANENT == 0 {
			remaining = append(remaining, entry)
			continue
		}
		entry.Flags |= netlink.NTF_SELF
		if err := netlink.NeighDel(&entry); err != nil {
			return fmt.Errorf("removing local gateway FDB entry from %s: %w", c.bridgeName, err)
		}
	}
	c.entries = remaining
	return nil
}
