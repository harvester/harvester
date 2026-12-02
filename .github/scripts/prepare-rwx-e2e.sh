#!/usr/bin/env bash
# Prepare the existing disposable harvester-dev cluster for the Robot baseline.
set -euo pipefail

: "${LAB_CONFIG:?}"
: "${KUBECONFIG:?}"
: "${TESTS_DIR:?}"
: "${TEST_RESULTS_DIR:?}"

mkdir -p "$TEST_RESULTS_DIR"

# Read this runner's actual data uplink; tests must not guess mgmt/VLAN 2011.
rwx_cluster_network=$(yq -er '.harvester.cluster_network.name' "$LAB_CONFIG")
rwx_uplink=$(yq -er '.harvester.cluster_network.uplink' "$LAB_CONFIG")
rwx_vlan_id=$(yq -er '.harvester.vm_network.vlan_id' "$LAB_CONFIG")

env_file="$TESTS_DIR/harvester_robot_tests/.env"
{
  printf 'RWX_CLUSTER_NETWORK=%q\n' "$rwx_cluster_network"
  printf 'RWX_UPLINK=%q\n' "$rwx_uplink"
  printf 'RWX_VLAN_ID=%q\n' "$rwx_vlan_id"
  # CIDR parsing accepts netmasks, so no runner Python dependency is needed.
  lab_cidrs=$(yq -er \
    '[.networks.nat, .networks.mgmt, .networks.data] |
     map(.bridge_ip + "/" + .netmask) | join(",")' "$LAB_CONFIG")
  printf 'RWX_LAB_CIDRS=%q\n' "$lab_cidrs"
  for variable in RWX_CIDR RWX_VM_ADDRESS RWX_HOST_RANGE RWX_VIP_RANGE \
                  RWX_EXCLUDE RWX_RECOVERY_TIMEOUT RWX_HOLDER_IMAGE; do
    if [[ -v "$variable" ]]; then
      printf '%s=%q\n' "$variable" "${!variable}"
    fi
  done
} >> "$env_file"

# Verify the APIs required by the suite. Robot checks NetworkFS Manager readiness.
kubectl --request-timeout=30s get crd \
  hostnetworkconfigs.network.harvesterhci.io networkfilesystems.harvesterhci.io

# The golden cluster predates chart changes; the image-patching step only updates
# Harvester and its webhook. Apply the chart's EndpointSlice read permissions too.
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
rbac_file="$TEST_RESULTS_DIR/networkfs-rbac.yaml"
helm template harvester "$script_dir/../../deploy/charts/harvester" \
  --namespace harvester-system --show-only templates/networkfs-manager-rbac.yaml \
  > "$rbac_file"
kubectl --request-timeout=30s apply -f "$rbac_file"
manager_account=$(yq -Ner 'select(.kind == "ClusterRoleBinding") |
  .subjects[0].name' "$rbac_file")
for verb in get list watch; do
  kubectl --request-timeout=30s auth can-i "$verb" endpointslices.discovery.k8s.io \
    --all-namespaces --as="system:serviceaccount:harvester-system:$manager_account"
done

kubectl --request-timeout=30s -n harvester-system get pods -o json |
  jq '[.items[] | select(.metadata.name | contains("networkfs-manager")) |
       {name: .metadata.name, containers: .status.containerStatuses}]' \
  > "$TEST_RESULTS_DIR/networkfs-images.json"
