#!/usr/bin/env bash
# Resolve the deployed Harvester image, including direct Deployment updates.
set -euo pipefail

if [[ -n "${IMAGE:-}" ]]; then
	printf '%s\n' "$IMAGE"
	exit 0
fi

if ! image="$(kubectl -n harvester-system get deployment harvester -o json | jq -er '
	.spec.template.spec.containers[] |
	select(.name == "apiserver") |
	.image | select(type == "string" and length > 0)
')"; then
	echo "Cannot read the Harvester apiserver image from harvester-system/harvester; set IMAGE to override." >&2
	exit 1
fi

printf '%s\n' "$image"
