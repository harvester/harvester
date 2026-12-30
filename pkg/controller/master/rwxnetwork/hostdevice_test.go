package rwxnetwork

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestClusterNetworkHostDevice(t *testing.T) {
	tests := []struct {
		cn   string
		vlan uint16
		want string
	}{
		{cn: "rwx", vlan: 0, want: "rwx-br"},
		{cn: "rwx", vlan: 1, want: "rwx-br"},
		{cn: "rwx", vlan: 2, want: "rwx-br.2"},
		{cn: "rwx", vlan: 2017, want: "rwx-br.2017"},
		{cn: "mgmt", vlan: 100, want: "mgmt-br.100"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, ClusterNetworkHostDevice(tt.cn, tt.vlan), "%s vlan %d", tt.cn, tt.vlan)
	}
}

func TestSameHostNetworkVlan(t *testing.T) {
	assert.True(t, SameHostNetworkVlan(0, 0))
	assert.True(t, SameHostNetworkVlan(0, 1))
	assert.True(t, SameHostNetworkVlan(1, 0))
	assert.True(t, SameHostNetworkVlan(2017, 2017))
	assert.False(t, SameHostNetworkVlan(1, 2))
	assert.False(t, SameHostNetworkVlan(0, 2017))
}
