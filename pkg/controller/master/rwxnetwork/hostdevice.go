package rwxnetwork

import (
	networkutils "github.com/harvester/harvester-network-controller/pkg/utils"
)

// IsNativeHostNetworkVlan reports whether a HostNetworkConfig on vlan places its address
// directly on the cluster network bridge. VLAN 0 (untagged) and VLAN 1 (the bridge's
// native VLAN) reach the host untagged on the bridge itself, so the network controller
// does not create a VLAN sub-interface for them.
func IsNativeHostNetworkVlan(vlan uint16) bool {
	return vlan == 0 || vlan == 1
}

// SameHostNetworkVlan reports whether two VLAN IDs land on the same host interface.
func SameHostNetworkVlan(a, b uint16) bool {
	return a == b || (IsNativeHostNetworkVlan(a) && IsNativeHostNetworkVlan(b))
}

// ClusterNetworkHostDevice returns the host interface that holds the HostNetworkConfig
// address for clusterNetwork and vlan: the bridge for VLAN 0/1, otherwise <cn>-br.<vlan>.
// It mirrors GetClusterNetworkHostDevice in harvester-network-controller and should be
// replaced by it once the vendored network controller provides that helper.
func ClusterNetworkHostDevice(clusterNetwork string, vlan uint16) string {
	if IsNativeHostNetworkVlan(vlan) {
		return networkutils.GenerateBridgeName(clusterNetwork)
	}
	return networkutils.GetClusterNetworkVlanDevice(clusterNetwork, vlan)
}
