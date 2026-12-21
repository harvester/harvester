# Run Kopia maintenance on demand

The [helper](kopia-maintenance.sh) creates one Job from the controller-managed
`kopia-maintenance-quick` or `kopia-maintenance-full` CronJob in `longhorn-system`.
It uses the existing command, Secret references, cache, and resource limits.
The Job image is read from the `apiserver` container of the
`harvester-system/harvester` Deployment, including direct image updates that
Helm values or the CronJob may not yet reflect. Set `IMAGE` to override it.
The helper requires permission to read that Deployment. No controller rebuild
or schedule change is needed.

The backup target must be S3, have `configured: True`, and enable both
`thirdPartyBackupEnabled` and `kopiaGCEnabled`. Wait for the controller to create
both CronJobs before running the helper. The helper requires `kubectl` and `jq`.

```bash
export KUBECONFIG=/home/webber/.kube/ipxe.yaml

# Preview the full maintenance Job; only reads cluster resources.
bash hack/kopia-maintenance.sh full --dry-run

# Run one quick or full maintenance cycle now.
bash hack/kopia-maintenance.sh quick
bash hack/kopia-maintenance.sh full
```

Run one cycle at a time. The helper rejects unfinished maintenance Jobs and
running maintenance Pods, including runs of the other maintenance type. This is
a preflight check, not a lock: a scheduled run or another user can still start
maintenance afterward. Choose a time away from scheduled runs and avoid concurrent
manual invocations. Each CronJob's `Forbid` policy only covers its own scheduling.

The helper prints the Job name and commands to follow logs and inspect its result.
Wait for the quick Job to finish before trying full maintenance. A successful run
has a `Complete=True` Job condition; inspect the Pod logs for the maintenance work
performed. The unchanged template uses `backoffLimit: 0`, so a failed run requires
another manual invocation after the cause is addressed.

Manual Jobs retain the CronJob owner reference, so the controller can stop them
when changing the backup target. They also retain the existing finished-Job TTL
(one hour); CronJob history cleanup may remove them sooner. Capture logs promptly.

Full maintenance keeps Kopia's normal deletion safety windows. Success does not
mean all unreferenced S3 objects disappear immediately; reclamation can require
later cycles. The helper does not add `--safety=none`.
