#!/usr/bin/env bash
# Render and apply an inspection Job using the deployed Harvester image.
set -euo pipefail

usage() {
	cat <<EOF
Usage: KUBECONFIG=/path/to/kubeconfig $0 [restic|kopia] [--dry-run]

Uses the apiserver image from harvester-system/harvester. Set IMAGE to override.
--dry-run prints the rendered YAML without creating resources.
Requires kubectl, jq, and envsubst. Uses the current kubectl context.
EOF
}

if [[ "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
	usage
	exit 0
fi
ENGINE="${1:-}"
if [[ "$ENGINE" != "restic" && "$ENGINE" != "kopia" ]]; then
	usage >&2
	exit 1
fi
if (( $# > 2 )) || [[ -n "${2:-}" && "$2" != "--dry-run" ]]; then
	usage >&2
	exit 1
fi
for command in kubectl jq envsubst; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "Required command not found: $command" >&2
		exit 1
	fi
done

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
HARVESTER_IMAGE="$(bash "$SCRIPT_DIR/harvester-image.sh")"
export HARVESTER_IMAGE
# Only replace the image; preserve variables used by the containers' scripts.
MANIFEST="$(envsubst '${HARVESTER_IMAGE}' < "$SCRIPT_DIR/$ENGINE-inspect.yaml")"
if [[ "${2:-}" == "--dry-run" ]]; then
	printf '%s\n' "$MANIFEST"
	exit 0
fi

printf '%s\n' "$MANIFEST" | kubectl apply -f -
