// SPDX-License-Identifier:Apache-2.0

package infra

import (
	"bytes"
	"fmt"
	"html/template"
	"net"
	"os"
	"path/filepath"
	"runtime"

	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/e2etests/pkg/frr"
	"github.com/openperouter/openperouter/e2etests/pkg/ipfamily"
	"github.com/openperouter/openperouter/e2etests/pkg/networklayerprotocol"
	corev1 "k8s.io/api/core/v1"
)

const (
	HostARedIPv4     = "192.168.20.2"
	HostABlueIPv4    = "192.168.21.2"
	HostADefaultIPv4 = "192.168.22.2"
	HostBRedIPv4     = "192.169.20.2"
	HostBBlueIPv4    = "192.169.21.2"
	HostSRV6RedIPv4  = "192.170.20.2"
	HostSRV6BlueIPv4 = "192.170.21.2"

	HostARedIPv6     = "2001:db8:20::2"
	HostABlueIPv6    = "2001:db8:21::2"
	HostBRedIPv6     = "2001:db8:169:20::2"
	HostBBlueIPv6    = "2001:db8:169:21::2"
	HostSRV6RedIPv6  = "2001:db8:170:20::2"
	HostSRV6BlueIPv6 = "2001:db8:170:21::2"

	HEncaps    SRv6EncapBehavior = "H_Encaps"
	HEncapsRed SRv6EncapBehavior = "H_Encaps_Red"

	EnableBFD = true
)

var (
	LeafAConfig = Leaf{
		VTEPIP:       "100.64.0.1",
		SpineAddress: "192.168.1.0",
		Container:    LeafAContainer,
	}
	LeafBConfig = Leaf{
		VTEPIP:       "100.64.0.2",
		SpineAddress: "192.168.1.2",
		Container:    LeafBContainer,
	}
	LeafSRV6Config = Leaf{
		RouterID:     "100.65.0.1",
		UpdateSource: "2001:db8:1234::1",
		ISISNet:      "49.0001.0000.0000.0001.00",
		SRv6: &SRv6Config{
			Prefix:        "fd00:0:10::/48",
			EncapBehavior: HEncapsRed,
		},
		Container: LeafSRV6Container,
	}
	LeafKind1Config = LeafKind{
		ASN:               64512,
		SpinePeerAddress:  "192.168.1.4",
		Container:         KindLeaf1Container,
		ToSwitchInterface: "toswitch1",
		ISISNet:           "49.0001.0000.0000.0004.00",
	}
	LeafKind2Config = LeafKind{
		ASN:               64513,
		SpinePeerAddress:  "192.168.1.6",
		Container:         KindLeaf2Container,
		ToSwitchInterface: "toswitch2",
		ISISNet:           "49.0001.0000.0000.0005.00",
	}

	EmptyLeafConfig = LeafConfiguration{
		Default: Addresses{
			IPV4: []string{},
			IPV6: []string{},
		},
		Red: Addresses{
			IPV4:         []string{},
			IPV6:         []string{},
			RouteTargets: RouteTargets{},
		},
		Blue: Addresses{
			IPV4:         []string{},
			IPV6:         []string{},
			RouteTargets: RouteTargets{},
		},
	}
)

type LeafConfiguration struct {
	Leaf
	Red          Addresses
	Blue         Addresses
	Default      Addresses
	PERouterASN  uint32
	TemplateName string
}

type LeafKindConfiguration struct {
	RouterID              string
	SRv6                  *SRv6Config
	Networks              map[string][]string
	VTEPIP                string
	ASN                   int
	SpinePeerAddress      string
	ToSwitchInterface     string
	ISISNet               string
	TemplateName          string
	EnableBFD             bool
	RedistributeConnected bool
	Neighbors             []Neighbor
	NextHopSelf           bool
	PERouterASN           uint32
	PeerIPFamily          ipfamily.Family
	BGPAddressFamilies    []networklayerprotocol.NLP
	Password              string
	ISISInterfaces        []LeafKindISISInterface
}

// LeafKindISISInterface holds the IS-IS configuration of a leafkind interface.
type LeafKindISISInterface struct {
	// Name is the leafkind interface to configure.
	Name string
	// ISIS enables IS-IS on the interface.
	ISIS bool
	// PointToPoint enables point-to-point circuit mode on the interface.
	// Requires ISIS.
	PointToPoint bool
}

// Neighbor represents a BGP neighbor with its ID (IP address or interface)
// and type.
type Neighbor struct {
	ID          string
	IsInterface bool
	Password    string
}

type RouteTargets struct {
	ImportRTs []v1alpha1.RouteTarget
	ExportRTs []v1alpha1.RouteTarget
}

type Addresses struct {
	RedistributeConnected bool
	IPV4                  []string
	IPV6                  []string
	RouteTargets          RouteTargets
}

type Leaf struct {
	VTEPIP       string
	SpineAddress string
	RouterID     string
	UpdateSource string
	ISISNet      string
	SRv6         *SRv6Config
	frr.Container
}

type SRv6Config struct {
	Prefix        string
	EncapBehavior SRv6EncapBehavior
}

type SRv6EncapBehavior string

type LeafKind struct {
	ASN               int
	SpinePeerAddress  string
	ToSwitchInterface string
	ISISNet           string
	frr.Container
}

func (l Leaf) VTEPPrefix() string {
	return l.VTEPIP + "/32"
}

// LeafConfigToFRR reads a Go template from the testdata directory and generates a string.
func LeafConfigToFRR(config LeafConfiguration) (string, error) {
	if config.TemplateName == "" {
		config.TemplateName = "leaf.tmpl"
	}
	if config.PERouterASN == 0 {
		config.PERouterASN = 64514
	}
	_, currentFile, _, _ := runtime.Caller(0) // current file's path
	templatePath := filepath.Join(filepath.Dir(currentFile), "testdata", config.TemplateName)

	// Read the template file
	tmplContent, err := os.ReadFile(templatePath)
	if err != nil {
		return "", err
	}

	tmpl, err := template.New(config.TemplateName).Parse(string(tmplContent))
	if err != nil {
		return "", err
	}

	var result bytes.Buffer
	if err := tmpl.Execute(&result, config); err != nil {
		return "", err
	}

	return result.String(), nil
}

// LeafKindConfigToFRR reads a Go template from the testdata directory and generates a string for leafkind.
func LeafKindConfigToFRR(config LeafKindConfiguration) (string, error) {
	if config.TemplateName == "" {
		config.TemplateName = "leafkind.tmpl"
	}
	_, currentFile, _, _ := runtime.Caller(0) // current file's path
	templatePath := filepath.Join(filepath.Dir(currentFile), "testdata", config.TemplateName)

	// Read the template file
	tmplContent, err := os.ReadFile(templatePath)
	if err != nil {
		return "", err
	}

	tmpl, err := template.New(config.TemplateName).Funcs(template.FuncMap{
		"safiAFIKey": networklayerprotocol.SAFIAFIKey,
	}).Parse(string(tmplContent))
	if err != nil {
		return "", err
	}

	var result bytes.Buffer
	if err := tmpl.Execute(&result, config); err != nil {
		return "", err
	}

	return result.String(), nil
}

// UpdateConfig updates the leafkind configuration file with the given configuration.
// It takes nodes and automatically builds the neighbors list from their IPs.
// The behavior can be modified via options.
func (l LeafKind) UpdateConfig(nodes []corev1.Node, config LeafKindConfiguration) error {
	if config.PeerIPFamily == "" {
		config.PeerIPFamily = ipfamily.IPv4
	}
	if len(config.BGPAddressFamilies) == 0 {
		config.BGPAddressFamilies = []networklayerprotocol.NLP{
			{
				AFI:  networklayerprotocol.IPv4,
				SAFI: networklayerprotocol.Unicast,
			},
		}
	}
	if config.PERouterASN == 0 {
		config.PERouterASN = 64514
	}
	if config.ASN == 0 {
		config.ASN = l.ASN
	}
	if config.SpinePeerAddress == "" {
		config.SpinePeerAddress = l.SpinePeerAddress
	}
	if config.ToSwitchInterface == "" {
		config.ToSwitchInterface = l.ToSwitchInterface
	}
	if config.ISISNet == "" {
		config.ISISNet = l.ISISNet
	}

	neighbors := []Neighbor{}
	for _, node := range nodes {
		neighbor, err := NeighborForFamily(l.Container.Name, node.Name, config.PeerIPFamily)
		if err != nil {
			return err
		}
		neighbor.Password = config.Password
		neighbors = append(neighbors, neighbor)
	}
	config.Neighbors = neighbors

	configString, err := LeafKindConfigToFRR(config)
	if err != nil {
		return err
	}

	return l.ReloadConfig(configString)
}

// Configure renders and reloads the leafkind configuration with the neighbors
// set explicitly in config instead of deriving them from the node addresses,
// defaulting the unset fields.
func (l LeafKind) Configure(config LeafKindConfiguration) error {
	if len(config.BGPAddressFamilies) == 0 {
		config.BGPAddressFamilies = []networklayerprotocol.NLP{
			{
				AFI:  networklayerprotocol.IPv4,
				SAFI: networklayerprotocol.Unicast,
			},
		}
	}
	if config.PERouterASN == 0 {
		config.PERouterASN = 64514
	}
	if config.ASN == 0 {
		config.ASN = l.ASN
	}
	if config.SpinePeerAddress == "" {
		config.SpinePeerAddress = l.SpinePeerAddress
	}
	if config.ToSwitchInterface == "" {
		config.ToSwitchInterface = l.ToSwitchInterface
	}
	if config.ISISNet == "" {
		config.ISISNet = l.ISISNet
	}

	configString, err := LeafKindConfigToFRR(config)
	if err != nil {
		return err
	}

	return l.ReloadConfig(configString)
}

// EnableISISPointToPoint runs IS-IS in point-to-point mode on the leaf side
// of the unnumbered links to the given nodes.
func (l LeafKind) EnableISISPointToPoint(nodes []corev1.Node) error {
	return l.configureNodeLinksISIS(nodes, LeafKindISISInterface{ISIS: true, PointToPoint: true})
}

// DisableISISPointToPoint restores the leaf side of the unnumbered links to
// the given nodes to their baseline configuration, without IS-IS. FRR rejects
// removing `isis network point-to-point` once `ipv6 router isis` is gone from
// the interface, so point-to-point mode is dropped first.
func (l LeafKind) DisableISISPointToPoint(nodes []corev1.Node) error {
	if err := l.configureNodeLinksISIS(nodes, LeafKindISISInterface{ISIS: true}); err != nil {
		return fmt.Errorf("failed to disable point-to-point mode on %s: %w", l.Name, err)
	}
	if err := l.configureNodeLinksISIS(nodes, LeafKindISISInterface{}); err != nil {
		return fmt.Errorf("failed to disable IS-IS on %s: %w", l.Name, err)
	}
	return nil
}

// configureNodeLinksISIS applies the IS-IS settings of iface to the leaf
// side of the unnumbered link to each of the given nodes.
func (l LeafKind) configureNodeLinksISIS(nodes []corev1.Node, iface LeafKindISISInterface) error {
	ifaces := []LeafKindISISInterface{}
	for _, node := range nodes {
		neighbor, err := NeighborForFamily(l.Container.Name, node.Name, ipfamily.Unnumbered)
		if err != nil {
			return err
		}
		iface.Name = neighbor.ID
		ifaces = append(ifaces, iface)
	}
	return l.UpdateConfig(nodes, LeafKindConfiguration{ISISInterfaces: ifaces})
}

func (l Leaf) Configure(leafConfig LeafConfiguration) error {
	leafConfig.Leaf = l

	if l.SRv6 != nil {
		leafConfig.TemplateName = "leaf.srv6.tmpl"
	}

	config, err := LeafConfigToFRR(leafConfig)
	if err != nil {
		return err
	}
	return l.ReloadConfig(config)
}

// ChangePrefixes updates the leaf configuration with the given prefixes for each VRF.
func (l Leaf) ChangePrefixes(defaultPrefixes, redPrefixes, bluePrefixes []string) error {
	defaultIPv4, defaultIPv6 := SeparateIPFamilies(defaultPrefixes)
	redIPv4, redIPv6 := SeparateIPFamilies(redPrefixes)
	blueIPv4, blueIPv6 := SeparateIPFamilies(bluePrefixes)

	return l.Configure(LeafConfiguration{
		Default: Addresses{IPV4: defaultIPv4, IPV6: defaultIPv6},
		Red:     Addresses{IPV4: redIPv4, IPV6: redIPv6},
		Blue:    Addresses{IPV4: blueIPv4, IPV6: blueIPv6},
	})
}

// RedistributeConnected updates the leaf configuration to redistribute connected
// prefixes.
func (l Leaf) RedistributeConnected() error {
	return l.Configure(LeafConfiguration{
		Red:     Addresses{RedistributeConnected: true},
		Blue:    Addresses{RedistributeConnected: true},
		Default: Addresses{RedistributeConnected: true},
	})
}

// RemovePrefixes removes all prefixes from the leaf configuration.
func (l Leaf) RemovePrefixes() error {
	return l.ChangePrefixes([]string{}, []string{}, []string{})
}

// Reset resets Leaf configuration to default values.
func (l Leaf) Reset() error {
	return l.Configure(LeafConfiguration{})
}

// SeparateIPFamilies separates a slice of CIDR prefixes into IPv4 and IPv6 slices
func SeparateIPFamilies(prefixes []string) ([]string, []string) {
	var ipv4Prefixes []string
	var ipv6Prefixes []string

	for _, prefix := range prefixes {
		_, ipNet, err := net.ParseCIDR(prefix)
		if err != nil {
			continue
		}

		if ipNet.IP.To4() != nil {
			ipv4Prefixes = append(ipv4Prefixes, prefix)
		} else {
			ipv6Prefixes = append(ipv6Prefixes, prefix)
		}
	}

	return ipv4Prefixes, ipv6Prefixes
}
