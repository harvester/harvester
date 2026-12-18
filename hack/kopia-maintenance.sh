#!/usr/bin/env bash
# Run the controller's existing Kopia maintenance template once.
set -euo pipefail

usage() {
	cat <<EOF
Usage: KUBECONFIG=/path/to/kubeconfig $0 [quick|full] [--dry-run]

Requires an S3 backup target with configured=True, thirdPartyBackupEnabled=true,
and kopiaGCEnabled=true. --dry-run prints the Job without creating it.
Uses the deployed Harvester apiserver image; set IMAGE to override.
EOF
}

fail() {
	echo "$*" >&2
	exit 1
}

if [[ "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
	usage
	exit 0
fi
MODE="${1:-quick}"
if [[ "$MODE" != "quick" && "$MODE" != "full" ]]; then
	usage >&2
	exit 1
fi
if (( $# > 2 )) || [[ -n "${2:-}" && "$2" != "--dry-run" ]]; then
	usage >&2
	exit 1
fi
for command in kubectl jq; do
	command -v "$command" >/dev/null 2>&1 || fail "Required command not found: $command"
done
[[ -n "${KUBECONFIG:-}" && -f "$KUBECONFIG" ]] || fail "Set KUBECONFIG to one kubeconfig file."

KUBECTL=(kubectl --kubeconfig "$KUBECONFIG" --namespace longhorn-system)
CRON="kopia-maintenance-$MODE"
JOB="$CRON-manual-$(date -u +%Y%m%d%H%M%S)-$RANDOM"

check_target() {
	local setting
	setting="$("${KUBECTL[@]}" get settings.harvesterhci.io backup-target -o json)"
	if ! jq -e '
		(.value | fromjson) as $target |
		$target.type == "s3" and
		$target.thirdPartyBackupEnabled == true and
		$target.kopiaGCEnabled == true and
		any(.status.conditions[]?; .type == "configured" and .status == "True")
	' <<<"$setting" >/dev/null; then
		fail "Requires a configured S3 target with third-party backups and Kopia GC enabled."
	fi
}

check_jobs() {
	local jobs active
	jobs="$("${KUBECTL[@]}" get jobs -o json)"
	active="$(jq -r '
		.items[] |
		select(any(.metadata.ownerReferences[]?;
			.kind == "CronJob" and .controller == true and
			(.name == "kopia-maintenance-quick" or .name == "kopia-maintenance-full"))) |
		select(any(.status.conditions[]?;
			(.type == "Complete" or .type == "Failed") and .status == "True") | not) |
		.metadata.name
	' <<<"$jobs")"
	[[ -z "$active" ]] || fail "Maintenance Jobs are still running: $active"
}

check_pods() {
	local pods active
	pods="$("${KUBECTL[@]}" get pods -l harvesterhci.io/kopia-maintenance=true -o json)"
	active="$(jq -r '
		.items[] | select(.status.phase != "Succeeded" and .status.phase != "Failed") |
		.metadata.name
	' <<<"$pods")"
	[[ -z "$active" ]] || fail "Maintenance Pods are still running: $active"
}

check_target
# Best-effort check: another invocation or scheduled Job can still start later.
check_jobs
check_pods

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
IMAGE="$(bash "$SCRIPT_DIR/harvester-image.sh")"

# kubectl retains the CronJob owner reference, so target changes can stop this
# run through the controller's existing maintenance cleanup.
MANIFEST="$("${KUBECTL[@]}" create job "$JOB" --from="cronjob/$CRON" --dry-run=client -o json)"
MANIFEST="$(jq -e --arg image "$IMAGE" '
	if any(.spec.template.spec.containers[]; .name == "maintenance") then
		(.spec.template.spec.containers[] | select(.name == "maintenance")) |=
			(.image = $image | .imagePullPolicy = "Always")
	else
		error("CronJob template has no maintenance container")
	end
' <<<"$MANIFEST")"
if [[ "${2:-}" == "--dry-run" ]]; then
	printf '%s\n' "$MANIFEST"
	exit 0
fi

printf '%s\n' "$MANIFEST" | "${KUBECTL[@]}" create -f -
printf '\nFollow logs:\n  '
printf '%q ' "${KUBECTL[@]}" logs -f "job/$JOB" --pod-running-timeout=5m
printf '\nCheck result:\n  '
printf '%q ' "${KUBECTL[@]}" get "job/$JOB"
printf '\n'
