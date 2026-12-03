# Local CAPI/Kubemark scale-up POC

This e2e suite checks whether an unschedulable Pod causes this repository's
autoscaler to scale a Cluster API MachineDeployment from one to two Kubemark
workers.

## Requirements

- Linux/amd64 with the Docker CLI, buildx, and an accessible running daemon.
  The daemon must support mounting its socket into containers.
- Go 1.26 or newer, Make, enough local disk/RAM for Kubernetes images and a
  one-time Kubernetes-source build, and network access to upstream images and
  CAPI/CAPD release manifests.

Check dependencies with `make -C test check-e2e-deps`. On Ubuntu Linux/amd64,
install missing dependencies with `make -C test install-e2e-deps`.

From the repository root, run:

```sh
make test-e2e
```

## Versions and limitation

The test uses kind v0.33.0, CAPI/CAPD v1.14.4, CAPK source v0.13.0 (commit
`53f20c0287b1f04b456a66b94d9328fa28f9d323`), and Kubernetes/Kubemark
v1.37.0 (commit `f54c212e3a2f75d674b717a9b29052b20b60aefc`). This
repository's autoscaler is built from your working tree. CAPK v0.13.0 only
documents Kubernetes 1.35 support; **CAPK with 1.37 is experimental**. The
first Ready worker is a compatibility gate: if it cannot register, investigate
and stop rather than downgrading this repository or declaring the scale-up
test successful.

## Known issues

If kube-proxy does not become ready because the host reaches its inotify
instance limit, run `sudo sysctl -w fs.inotify.max_user_instances=1024` on the
host and retry the test.
