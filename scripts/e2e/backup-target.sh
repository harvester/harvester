#!/bin/bash
# Lifecycle of the per-job MinIO backup target on an E2E runner.
set -euo pipefail
umask 077

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
owner=$(printf '%s' "${GITHUB_REPOSITORY:?}:${RUNNER_NAME:?}" | sha256sum | cut -c1-16)
run="${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}"
name="harvester-e2e-minio-$owner-$run"
state_dir="${RUNNER_TEMP:?}/$name"
owner_label="io.harvester.e2e-minio.owner=$owner"
run_label="io.harvester.e2e-minio.run=$run"
bucket="harvester-e2e"

remove_minio() {
    local rc=0
    docker ps -aq --filter "label=$owner_label" "$@" |
        xargs -r docker rm --force --volumes || rc=1
    docker volume ls -q --filter "label=$owner_label" "$@" |
        xargs -r docker volume rm || rc=1
    return "$rc"
}

start() {
    local host=${1:?Management bridge IP is required}
    local image port endpoint repo_password

    # A runner executes one job at a time. Other runners on this host have
    # different owner labels, so recovering from an interrupted job is isolated.
    remove_minio
    for stale_state in "${RUNNER_TEMP:?}/harvester-e2e-minio-$owner-"*; do
        [[ -d $stale_state ]] || continue
        rm -rf -- "$stale_state"
    done
    mkdir -p "$state_dir"
    image="harvester-e2e-minio:$(sha256sum "$script_dir/Dockerfile.minio" | cut -c1-16)"
    docker buildx build --load -f "$script_dir/Dockerfile.minio" -t "$image" "$script_dir"

    MINIO_ROOT_USER=$(openssl rand -hex 10)
    MINIO_ROOT_PASSWORD=$(openssl rand -hex 32)
    repo_password=$(openssl rand -hex 32)
    export MINIO_ROOT_USER MINIO_ROOT_PASSWORD
    if [[ ${GITHUB_ACTIONS:-} == true ]]; then
        echo "::add-mask::$MINIO_ROOT_USER"
        echo "::add-mask::$MINIO_ROOT_PASSWORD"
        echo "::add-mask::$repo_password"
    fi
    printf 'MINIO_ROOT_USER=%s\nMINIO_ROOT_PASSWORD=%s\n' \
        "$MINIO_ROOT_USER" "$MINIO_ROOT_PASSWORD" > "$state_dir/credentials"

    docker volume create --label "$owner_label" --label "$run_label" "$name"
    docker run -d --name "$name" --label "$owner_label" --label "$run_label" \
        --env-file "$state_dir/credentials" -e MINIO_BROWSER=off \
        --mount "type=volume,source=$name,target=/data" \
        -p "$host::9000" "$image" server /data --quiet
    port=$(docker port "$name" 9000/tcp)
    endpoint="http://$port"
    printf '%s\n' "$endpoint" > "$state_dir/endpoint"

    curl --noproxy '*' --fail --silent --show-error --max-time 5 \
        --retry 30 --retry-delay 2 --retry-connrefused --retry-all-errors \
        --retry-max-time 120 "$endpoint/minio/health/ready"
    # Older runner curl versions omit non-default ports from their SigV4
    # canonical Host. Supply that Host explicitly so the signatures agree.
    curl --noproxy '*' --fail --silent --show-error --max-time 30 \
        --aws-sigv4 'aws:amz:us-east-1:s3' \
        --header "Host: $host" \
        --user "$MINIO_ROOT_USER:$MINIO_ROOT_PASSWORD" \
        --request PUT "$endpoint/$bucket"
    echo "Temporary S3 bucket ready at $endpoint/$bucket"

    # Only pass storage connection details. Robot owns the Harvester setting.
    # The generated credentials are hexadecimal and safe to source from .env.
    printf '%s=%s\n' \
        BACKUP_TARGET_ENDPOINT "$endpoint" \
        BACKUP_TARGET_BUCKET_NAME "$bucket" \
        BACKUP_TARGET_BUCKET_REGION us-east-1 \
        BACKUP_TARGET_ACCESS_KEY_ID "$MINIO_ROOT_USER" \
        BACKUP_TARGET_SECRET_ACCESS_KEY "$MINIO_ROOT_PASSWORD" \
        BACKUP_TARGET_REPOSITORY_PASSWORD "$repo_password" > "$state_dir/robot.env"
    rm -f "$state_dir/credentials"
    if [[ -n ${GITHUB_ENV:-} ]]; then
        printf 'E2E_BACKUP_TARGET_ENV=%s\n' "$state_dir/robot.env" >> "$GITHUB_ENV"
    fi
}

save_logs() {
    [[ -n ${E2E_MINIO_LOG_DIR:-} ]] || return 0
    mkdir -p "$E2E_MINIO_LOG_DIR" || return 1
    docker logs "$name" > "$E2E_MINIO_LOG_DIR/minio.log" 2>&1 || true
}

stop() {
    local rc=0
    save_logs || rc=1
    remove_minio --filter "label=$run_label" || rc=1
    rm -rf -- "$state_dir" || rc=1
    return "$rc"
}

case ${1:-} in
    start) start "${2:?Management bridge IP is required}" ;;
    stop) stop ;;
    *) echo "Usage: $0 {start <management-bridge-ip>|stop}" >&2; exit 1 ;;
esac
