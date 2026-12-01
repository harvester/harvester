# E2E backup target

The [E2E workflow](../../.github/workflows/e2e-tests-factory.yml) creates a
temporary MinIO S3 target after resetting the CI cluster from its golden image.
The runner already has Docker access; no manual setup on the runner host is
required.

[backup-target.sh](backup-target.sh) builds MinIO from the pinned source revision
in [Dockerfile.minio](Dockerfile.minio). The workflow sets up Buildx for source
checksum verification and Go cache mounts, then loads the image into Docker.
The server publishes a dynamically allocated port on the
management bridge IP from `harvester-dev/config.yaml`, allowing both Harvester
and Longhorn to reach it. Its bucket, credentials, and data volume are created
for that job.

The helper writes a private `robot.env` file with `BACKUP_TARGET_ENDPOINT`,
`BACKUP_TARGET_BUCKET_NAME`, `BACKUP_TARGET_BUCKET_REGION`,
`BACKUP_TARGET_ACCESS_KEY_ID`, `BACKUP_TARGET_SECRET_ACCESS_KEY`, and
`BACKUP_TARGET_REPOSITORY_PASSWORD`. The repository password is generated
independently of the S3 credentials. The workflow
appends these values to a private environment file under `RUNNER_TEMP`, outside
the Docker build context, and passes it through `docker-run.sh --env`. This also
supports older tests without a `.dockerignore`. Credentials are masked in GitHub
Actions and the generated files are removed during cleanup.

CI never reads or modifies the Harvester `backup-target` Setting CR. Robot
configures it from these variables, waits for it to become ready, and runs the
backup/restore cases selected by `pr-baseline`. The tests runner resets a target
it created after all parallel suites finish. Existing matching targets are
reused; conflicting targets fail setup rather than losing their credentials.

S3 target setup and guest data verification require
[tests PR #3092](https://github.com/harvester/tests/pull/3092). Older tests can
run the existing baseline, but skip backup suites unless a target is already
configured or an NFS endpoint is supplied.

With those tests, the basic backup suite writes a guest file and verifies
SHA-256 after both restore modes. The workflow passes the node key from `admin.private_key_path`
in `harvester-dev/config.yaml` through the private environment file as
`SSH_PRIVATE_KEY`. The workflow overrides the Robot variable with `configured`
so failure diagnostics cannot print the node key; the SSH helper reads the real
key directly from the environment. Robot generates a separate guest keypair.
Its existing SSH helper uses the node as a jump host, enabling SSH forwarding
if needed.

The workflow's `always()` cleanup removes the container, volume, and credential
files, including after a test or setup failure. It saves MinIO logs with the test
artifacts before deleting the server. If Robot cannot reset the setting because
a backup is still in progress, CI still removes MinIO; the next job resets the
cluster from golden.
Startup also removes stale containers and volumes owned by the same runner
after a runner crash. Labels keep other runners' resources isolated.

For a local Docker/S3 smoke check, ensure Docker Buildx is installed and set
`GITHUB_REPOSITORY`, `RUNNER_NAME`,
`GITHUB_RUN_ID`, `GITHUB_RUN_ATTEMPT`, and `RUNNER_TEMP`, then run
`./scripts/e2e/backup-target.sh start 127.0.0.1` followed by
`./scripts/e2e/backup-target.sh stop`. Neither command requires a kubeconfig.
The connection details are in `$RUNNER_TEMP/harvester-e2e-minio-<owner>-<run>/robot.env`.

## Third-party VM backup and restore

When the selected tests branch contains
`tests/regression/backup/test_vm_backup_third_party.robot` and CDI storage is
`lvm`, the workflow runs that suite separately after `pr-baseline`. Its results
are stored under `third-party-backup` in the same artifact. The suite runs even
if baseline fails, and either failure makes the E2E job fail. Older tests
branches remain usable; the workflow logs a skip when the suite is absent or
LVM is disabled.

The suite reuses the per-job MinIO server and node SSH key, enables third-party
backups with the private repository password, and uses the existing CDI/LVM
provisioning helpers. Restic and Kopia each perform backup, new-VM restore,
replacement restore, and guest checksum validation. The separate invocation
allows baseline target/storage cleanup to finish before the new suite starts.
The tests runner still owns Setting configuration and cleanup; the workflow
never writes credentials directly to the cluster.

This development phase builds on Harvester #12481 and tests #3092/#3040, and
requires the backend behavior from Harvester #12013/#12383. Select the companion
tests development branch through `E2E-Tests-Repo` and `E2E-Tests-Branch` in the PR
body until those tests merge. No `E2E-Tests-Files` override is needed for the
third-party suite.
