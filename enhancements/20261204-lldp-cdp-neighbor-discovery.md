# LLDP and CDP Neighbor Discovery for Physical NICs

## Summary

Harvester shows the state and MAC address of each NIC on a host, but not what the NIC is plugged into. To find the switch and the switch port of a host NIC today, an administrator must log in to the switch, read MAC address tables, or trace cables in the rack.

This enhancement adds passive LLDP (IEEE 802.1AB) and CDP (Cisco Discovery Protocol) neighbor discovery to the network controller agent. For every physical NIC, Harvester reports the neighbor that the switch advertises: switch name, switch port, port VLAN, management address, port type, and capabilities. The data is published in the status of the existing `LinkMonitor` resource and shown on a new **Physical NICs** tab of the host details page. An optional transmit mode also advertises the Harvester node with LLDP, so the switch can show which host and NIC are on each port. vSphere offers the same feature for vSwitches as "Link Discovery".

### Related Issues

- https://github.com/harvester/harvester/issues/2554

## Motivation

- Customers that migrate from vSphere expect to see CDP and LLDP information next to each uplink. It is the first tool they use to verify cabling, port VLANs, and bonds.
- Many cabling and VLAN mistakes (a bond member on the wrong switch, a cable in the wrong port, a port with an unexpected native VLAN) are visible right away when the switch name, the switch port, and the port VLAN are shown next to the NIC. LLDP and CDP do not report whether a port is an access or a trunk port, so a port in the wrong mode is visible only when its native VLAN also differs from the expected one.
- Support engineers can read the neighbor information from a support bundle, because it is stored in a Kubernetes resource.

### Goals

- Discover LLDP and CDP neighbors on every physical NIC (link type `device`) of every node, including NICs that are members of a bond or that are not used by any cluster network.
- Passive (receive-only) mode by default. Nothing is sent to the network unless an administrator enables transmit mode.
- Optional LLDP transmit mode that advertises the node name, NIC name, OS, and management IP address to the switch.
- Store the neighbors in the `LinkMonitor` status, so that the UI, the API, `kubectl`, and support bundles can read them.
- Show the neighbors in the Harvester UI next to each NIC, together with the link state, MAC address, and (when it is available) the link speed.
- Warn when a NIC sees more than one neighbor. Standard 802.1D bridges never forward LLDP frames, so several neighbors on one NIC almost always mean that an unmanaged switch is in the path.
- No new OS packages, container images, or host services.

### Non-goals

- Sending CDP. CDP is a Cisco protocol; LLDP is the standard and is supported by Cisco switches as well.
- LLDP-MED, DCBX, or any configuration of the switch or the NIC from the received data. Harvester only reports what it receives.
- Network topology views across nodes. The data enables them, but a topology view is a separate UI feature.
- Discovery on virtual links (bonds, bridges, VLAN interfaces, VM taps). LLDP is a link-local protocol between two physical ports.

## Proposal

### User Stories

#### Story 1: Verify the cabling of a new node

Before: after racking a node, the administrator must ask the network team which switch ports the node is connected to, or read the switch MAC address table and map MAC addresses to NICs by hand.

After: the administrator opens **Hosts > _node_ > Physical NICs** and sees, for each NIC, the switch name, switch port, port VLAN, and switch management address. A NIC that is down or that is connected to the wrong switch is visible immediately.

#### Story 2: Troubleshoot a VM network that does not work on one node

Before: VMs on one node cannot reach a VLAN. The administrator suspects the switch port configuration but cannot see it from Harvester.

After: the Physical NICs tab shows that the uplink of that node reports port VLAN 1, while the uplinks of the other nodes report a different port VLAN. The administrator asks the network team to compare the configuration of that switch port with the others. The port VLAN is the untagged (native) VLAN of the port; LLDP and CDP do not report whether a port is an access or a trunk port, so Harvester shows only the VLAN and does not infer the port mode.

#### Story 3: Let the network team see the Harvester hosts on the switch

Before: the switch shows only MAC addresses on the ports that connect Harvester nodes.

After: with `TransmitReceive` mode, `show lldp neighbors` on the switch lists the Harvester node name, the NIC name (for example `eno1`), the Harvester version, and the node IP address for every port.

#### Story 4: Read the cabling from a support bundle

Support engineers can read `LinkMonitor` `nic` from the support bundle to see which switch ports every node uses, without a remote session.

### User Experience In Detail

1. Neighbor discovery is on by default in `Receive` mode. No action is required.
2. The host details page has a **Physical NICs** tab. It lists every physical NIC of the host, grouped by NIC:

   | Column | Source |
   |---|---|
   | State, MAC address | existing `LinkStatus` fields |
   | Speed | `LinkStatus.speed`, when the network controller reports it |
   | Connected to | LLDP System Name, or CDP Device ID (the system description is shown as a tooltip) |
   | Switch port | LLDP Port ID (and Port Description when it differs), or CDP Port ID |
   | Port VLAN | LLDP 802.1 Port VLAN ID, or CDP Native VLAN |
   | Management address | LLDP Management Address, or CDP Address |
   | Port type | LLDP 802.3 MAC/PHY MAU type, for example `10GBASE-T` or `1000BASE-T full duplex` |
   | Protocol | `LLDP`, `CDP`, or both. An LLDP entry and a CDP entry are merged into one row when they have the same device name and port ID, their management addresses do not conflict, and the match is unambiguous. Entries of the same protocol are never merged, because the agent reports one entry per chassis ID and port ID |

   The table also lists each neighbor once, even when two `LinkMonitor`s report it (see [Duplicate neighbors](#duplicate-neighbors-from-overlapping-linkmonitors)).

   A NIC without a neighbor shows "No LLDP or CDP neighbor discovered" (or "Link down"). When the mode of the `nic` `LinkMonitor` is `Disabled`, an information banner above the table states that neighbor discovery is disabled on the `nic` `LinkMonitor` and how to enable it, so an empty table is not mistaken for a switch that sends no frames. The banner does not say that discovery is off on the host: another `LinkMonitor` that matches the same NICs with mode `Receive` or `TransmitReceive` still runs discovery (and transmission) on them, as described in [Implementation Overview](#implementation-overview), and the table still shows the neighbors that such a `LinkMonitor` reports.
3. When a NIC reports more than one neighbor, a warning explains that a switch without LLDP support is probably in the path and that some of the devices are not directly connected.
4. An administrator can change the mode on the `nic` `LinkMonitor`:

   ```bash
   kubectl patch linkmonitor nic --type merge -p '{"spec":{"neighborDiscovery":{"mode":"TransmitReceive"}}}'
   ```

   The modes are:

   - `Disabled`: this `LinkMonitor` does not request discovery.
   - `Receive` (default): the agent receives LLDP and CDP frames. It sends nothing.
   - `TransmitReceive`: the agent receives LLDP and CDP frames, exactly as in `Receive` mode, and also sends LLDP frames. Both modes therefore receive LLDP; only `TransmitReceive` transmits it. CDP is never sent.

   A follow-up can expose this as a Harvester setting or as a field in the UI.
5. Neighbors expire when their TTL runs out (120 seconds for most switches), when a switch sends a shutdown frame (TTL 0), or immediately when the link goes down.

### API changes

`network.harvesterhci.io/v1beta1` `LinkMonitor`. Both changes are additive and optional.

```go
type LinkMonitorSpec struct {
	NodeSelector   map[string]string `json:"nodeSelector,omitempty"`
	TargetLinkRule TargetLinkRule    `json:"targetLinkRule,omitempty"`
	// NeighborDiscovery configures LLDP/CDP neighbor discovery on the physical
	// NICs (type device) that this link monitor matches.
	NeighborDiscovery *NeighborDiscovery `json:"neighborDiscovery,omitempty"`
}

// +kubebuilder:validation:Enum=Disabled;Receive;TransmitReceive
type NeighborDiscoveryMode string

type NeighborDiscovery struct {
	// Mode defaults to Receive when it is empty.
	Mode NeighborDiscoveryMode `json:"mode,omitempty"`
}

type LinkStatus struct {
	// ... existing fields ...
	Neighbors []LinkNeighbor `json:"neighbors,omitempty"`
}

type LinkNeighbor struct {
	Protocol            NeighborProtocol `json:"protocol"` // lldp | cdp
	ChassisID           string           `json:"chassisID,omitempty"`
	SystemName          string           `json:"systemName,omitempty"`
	SystemDescription   string           `json:"systemDescription,omitempty"`
	PortID              string           `json:"portID,omitempty"`
	PortDescription     string           `json:"portDescription,omitempty"`
	ManagementAddresses []string         `json:"managementAddresses,omitempty"`
	VLAN                int              `json:"vlan,omitempty"`
	MTU                 int              `json:"mtu,omitempty"`
	MAUType             string           `json:"mauType,omitempty"`
	Capabilities        []string         `json:"capabilities,omitempty"`
}
```

Example status on a node behind a MikroTik CRS510 (lab capture):

```yaml
status:
  linkStatus:
    p5820:
    - name: eno1
      type: device
      state: up
      mac: a4:bb:6d:98:a9:1d
      neighbors:
      - protocol: cdp
        chassisID: MikroTik
        systemName: MikroTik
        systemDescription: MikroTik 7.22.3 (stable) 2026-05-07 09:19:52
        portID: ether1
        managementAddresses: [10.0.0.6]
        capabilities: [router]
      - protocol: lldp
        chassisID: d0:ea:11:5d:d8:2c
        systemName: MikroTik
        systemDescription: MikroTik RouterOS 7.22.3 (stable) 2026-05-07 09:19:52 CRS510-8XS-2XQ
        portID: ether1
        portDescription: ether1
        managementAddresses: [10.0.0.6]
        capabilities: [bridge, router]
```

#### Duplicate neighbors from overlapping `LinkMonitor`s

When two `LinkMonitor`s request the same NIC (for example `nic` and another `LinkMonitor` with a broader link rule), the agent copies the same neighbor table into the status of both. A reader that collects the neighbors of a node from all `LinkMonitor`s sees every neighbor twice. The data model keeps both copies. Consumers deduplicate them with this identity key:

- node name, interface name, protocol, chassis ID, and port ID.

Rules:

- Two entries with the same key are copies of one neighbor, and the consumer keeps one of them. If their other fields differ, it keeps the entry from the `LinkMonitor` with the alphabetically first name, so the result is stable.
- Two entries with a different chassis ID or a different port ID are different neighbors, even when the system name is the same. They are never merged. This keeps the neighbors of an unmanaged switch (several chassis IDs on one NIC) and of a switch with several ports separate.
- The deduplication runs first. The multi-neighbor warning and the LLDP/CDP merge use the deduplicated list, so overlapping `LinkMonitor`s alone never cause the warning.

The fields contain no timestamps or TTL values, so the status changes only when a neighbor appears, disappears, or changes. Periodic LLDP refreshes do not update the resource.

## Design

### Alternatives considered

1. **Enable `lldpad` from the OS.** `open-lldp` (`lldpad`, `lldptool`) is already part of the Harvester OS image as a dependency of `fcoe-utils`, but it is not enabled. It was not chosen because:
   - `lldpad` does not decode CDP.
   - Once started, it sends and receives LLDP on every interface, including bridges and VM taps, unless every interface is configured with `lldptool`.
   - It also runs DCBX and can change the DCB/PFC settings of the NIC, which conflicts with RoCE setups that configure DCB with other tools.
   - Its state is available only through a CLI on each host. A controller would still be needed to publish it to Kubernetes, so it adds a host service without removing any code.
2. **An add-on with `lldpd`.** A DaemonSet that runs `lldpd` and a sidecar that publishes the neighbors to a CRD. It was not chosen because it adds a new image to build, scan, and air-gap, a new CRD, and duplicated link tracking, and the UI would still need the same tab. Neighbor information is basic host inventory, like the NIC state that Harvester already shows, so it does not need to be optional at install time.
3. **Built into the network controller agent (proposed).** The agent DaemonSet already runs privileged with `hostNetwork` on every node, already watches links with netlink, and already publishes `LinkMonitor`. Adding discovery there needs about 850 lines of Go (plus tests) with no new dependencies, images, or packages.

### Implementation Overview

network-controller-harvester:

- New package `pkg/network/lldp`:
  - `parse.go`: LLDP TLV decoder (Chassis ID, Port ID, TTL, Port Description, System Name, System Description, System Capabilities, Management Address, 802.1 Port VLAN ID, 802.3 MAC/PHY status and Maximum Frame Size) and CDP decoder (Device ID, Port ID, Addresses, Capabilities, Software Version, Platform, Native VLAN, Duplex, MTU).
  - `build.go`: LLDP frame builder for transmit mode. Chassis ID = node name (subtype local), Port ID = NIC name, System Description = node OS image and kernel version, Management Address = node InternalIP, Maximum Frame Size = NIC MTU.
  - `socket_linux.go`: one `AF_PACKET` socket per physical NIC, bound with `ETH_P_ALL` and a classic BPF filter that accepts only ethertype `0x88cc` and frames sent to `01:00:0c:cc:cc:cc`. Every other frame is dropped in the kernel, so the cost on busy links is negligible. `ETH_P_ALL` is needed because the Linux bridge forwards (consumes) CDP frames before a socket bound to the 802.2 protocol receives them. The socket joins both multicast groups with `PACKET_ADD_MEMBERSHIP`, so NICs that are not in promiscuous mode deliver the frames. Frames that the node sends itself (`PACKET_OUTGOING`) are ignored.
  - `manager.go`: one listener per NIC, the neighbor table with TTL expiry, the 30-second LLDP transmit loop (TTL 120 seconds, as in IEEE 802.1AB), and a change callback that enqueues the owning `LinkMonitor`s.
- `pkg/controller/agent/linkmonitor`: on every sync, the controller hands the matched `device` links to the manager according to `spec.neighborDiscovery.mode`, flushes neighbors of links that are down, and copies the neighbor table into `LinkStatus.Neighbors`. `compareLinkStatusList` now uses `reflect.DeepEqual`, because `LinkStatus` contains a slice.
- The `nic` `LinkMonitor` (created by the manager for all `device` links) is the natural owner. Any other `LinkMonitor` that matches physical NICs also gets neighbors, unless its mode is `Disabled`.
- Overlapping `LinkMonitor`s: the manager keeps the set of NICs that each `LinkMonitor` requests and runs one listener per NIC for the union of these sets.
  - A NIC is listened on while at least one matching `LinkMonitor` has mode `Receive` or `TransmitReceive`. A `Disabled` `LinkMonitor` requests nothing; it does not stop discovery that another `LinkMonitor` requests.
  - LLDP is sent on a NIC only while at least one matching `LinkMonitor` has mode `TransmitReceive`. `Receive` and `TransmitReceive` both receive LLDP and CDP; a `Receive` request never causes transmission.
  - The neighbors are copied only into the status of the `LinkMonitor`s that request discovery on that NIC. A `Disabled` `LinkMonitor` shows no neighbors.
  - When a `LinkMonitor` is deleted, or changes its mode or link rule, its request is removed and the rules above are applied again to the remaining requests. Transmission on a NIC stops when the last `TransmitReceive` request for that NIC is removed, even if `Receive` requests remain. The listener stops only when no remaining `LinkMonitor` requests that NIC.

harvester-ui-extension:

- `pkg/harvester/utils/link-neighbors.js`: collects the physical NICs of a node from all `LinkMonitor`s, removes duplicate copies of the same neighbor (identity key: node, interface, protocol, chassis ID, port ID; see [Duplicate neighbors](#duplicate-neighbors-from-overlapping-linkmonitors)), merges the LLDP and CDP entries of the same switch port (never two entries of the same protocol), and flags NICs with more than one neighbor after the deduplication.
- `pkg/harvester/detail/harvesterhci.io.host/HarvesterHostNics.vue`: the **Physical NICs** tab.

Notes for administrators (for the documentation):

- Some NICs run an LLDP agent in firmware that consumes LLDP frames before the OS sees them, for example Intel X710/XL710 and E810 (`ethtool --set-priv-flags <nic> disable-fw-lldp on`) and some Broadcom and NVIDIA (Mellanox) adapters. Harvester then shows no neighbor on that NIC.
- LLDP must be enabled on the switch port. Many switches enable it by default; some enable only CDP or only LLDP.
- Unmanaged and "smart plus" switches (for example the NETGEAR XS512EM and GSS116E in our lab) do not run LLDP and flood LLDP frames like regular multicast. A NIC behind such a switch reports every LLDP speaker of the segment. The UI shows a warning in that case.

### Test plan

Unit tests (included):

- LLDP and CDP frames captured from a MikroTik CRS510 (RouterOS 7.22) and LLDP frames from `lldpd` on Ubuntu are decoded into the expected fields.
- A frame built by the transmit code decodes back into the same values.
- Truncated and unrelated frames are rejected.
- The manager learns neighbors, does not report a change for a refresh, expires neighbors after the TTL, and stops listening when the owner goes away.
- UI: NIC collection per node, deduplication of the same neighbor reported by two `LinkMonitor`s (one row, no multi-neighbor warning), no deduplication of neighbors with the same protocol, interface, and port ID but a different chassis ID (or the same chassis ID but a different port ID), LLDP/CDP merge, no merge of neighbors that share a system name and port ID but have different chassis IDs, rows for NICs without neighbors, the multi-neighbor warning, and port formatting.

Integration (lab, Harvester v1.10.0-rc4 single node, patched agent image):

1. Receive mode: `kubectl get linkmonitor nic -o yaml` lists the CRS510 with both LLDP and CDP entries (port `ether1`, management address `10.0.0.6`) on `eno1` within 30 seconds of the agent start.
2. Unmanaged switch: the same NIC also lists the LLDP speakers behind a NETGEAR XS512EM (two DGX Spark hosts and three BMCs), and the UI shows the warning.
3. TransmitReceive mode: the CRS510 (`/ip/neighbor/print`) and `lldpd` on another host (`lldpcli show neighbors`) list `p5820`, port `eno1`, `Harvester v1.10.0-rc4 (kernel 6.12.0-160000.41-default)`, and `10.0.0.238`.
4. Back to Receive mode: the node stops sending, and the CRS510 removed the entry 116 seconds later (TTL 120 seconds).

To be added before release: a manager unit test for overlapping owners (one `Receive` and one `TransmitReceive` owner on the same NIC give one listener that transmits; removing the `TransmitReceive` owner stops transmission but keeps the listener; removing the last owner stops the listener), an integration test with two `LinkMonitor`s that match the same NIC with different modes (`Disabled` on `nic` and `TransmitReceive` on another `LinkMonitor`: the NIC is listened on and transmits, the Physical NICs tab shows the `nic` banner and the neighbors that the other `LinkMonitor` reports), an integration test with `nic` on `Receive` and another `LinkMonitor` on `TransmitReceive` for the same NIC (both statuses hold the same neighbor, and the tab shows each neighbor once without the multi-neighbor warning; behind an unmanaged switch, distinct chassis IDs stay separate rows), including deletion of each of them, a downgrade test that follows the procedure in [Upgrade strategy](#upgrade-strategy), a link-down test on a node with a spare NIC (the code flushes the neighbors of a link that is down; this was not lab-tested because the test node has a single NIC), a multi-node test on a cluster with a bond on managed switches, and a Robot test that checks `status.linkStatus[*][*].neighbors` on clusters that have an LLDP-capable switch (skipped otherwise).

### Upgrade strategy

- The CRD change is additive. Existing `LinkMonitor`s without `spec.neighborDiscovery` get the default `Receive` mode, so upgraded clusters show neighbors without any action.
- Receive mode sends nothing to the network, so enabling it by default has no effect on switches or other hosts.
- Downgrade: an older agent ignores `spec.neighborDiscovery` and does not discover neighbors, but it does not reliably remove the `neighbors` that the newer agent wrote:
  - The API server prunes `neighbors` only if the installed CRD no longer has the field. A rollback of the agent can leave the newer CRD installed.
  - The agent writes the status with a full update of the `LinkMonitor`, and the older agent's types do not have the `neighbors` field, so a write from the older agent removes `neighbors` from the entries of its node. However, the older agent writes only when the link state, as it decodes it, changes. Without a link change, the stale neighbors stay in the status and are never refreshed or expired.
  - Required post-downgrade state: no `neighbors` in any `LinkMonitor` status. Procedure: before the downgrade, set `spec.neighborDiscovery.mode` to `Disabled` on every `LinkMonitor` (the newer agent then removes the neighbors from the status), wait until `status.linkStatus[*][*].neighbors` is empty, and then downgrade. If the downgrade has already happened, remove the `neighbors` entries by hand with `kubectl edit linkmonitor <name>` (the `LinkMonitor` CRD has no status subresource, so the status is edited with the object).

## Note

- The local link speed and duplex of each NIC (from the kernel, not from LLDP) is a separate change in `LinkStatus.speed` (#12544, harvester/network-controller-harvester#480). The Physical NICs tab shows a Speed column when the field is present.
- Possible follow-ups: a Harvester setting or UI control for the mode, a per-cluster-network view that shows which switch ports each uplink uses, alerts when a bond's members are connected to unexpected switches, and Prometheus metrics for neighbor changes.
