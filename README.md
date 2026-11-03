# omni-infra-provider-lxd

A [Sidero Omni](https://www.siderolabs.com/omni/) infrastructure provider for
Canonical LXD and MicroCloud. Omni sends machine requests; the provider creates
Talos VMs in LXD for them, and deletes the VMs when Omni removes the requests.

Built and tested against Omni v1.13.2 (`github.com/siderolabs/omni/client`
v1.13.2), LXD 6.9 and Talos v1.14.

## How it works

For each machine request the provider runs these steps. Each step can run again
after a failure or a restart.

1. `validateRequest`: reads the machine-class provider data and checks the project
   against the allowed list (`--lxd-projects`).
2. `ensureImage`: asks Omni for the Image Factory disk image (`nocloud`, `amd64`,
   `qcow2`) of the request's schematic. The SideroLink join kernel arguments are part
   of the schematic, so the VM needs no cidata disk. The provider imports the image
   into LXD once, as `talos-<version>-<schematic[:8]>`, and requests that need the
   same image share the import.
3. `createVM`: creates a stopped VM. By default the VM name is the request ID, for
   example `ops-workers-x7k2pq`. When the machine class sets `name_prefix`, the
   name is `<name_prefix>-<n>`, for example `ops-cp-1` (see
   [VM names](#vm-names)). The provider stores the name in its state. All later
   steps and Deprovision use the stored name.
4. `mapUUID`: reads the VM's `volatile.uuid` (its SMBIOS UUID, which Omni uses as the
   machine ID) and links the machine to the request in Omni.
5. `hostnamePatch`: creates a Talos `HostnameConfig` patch, so the node's hostname is
   the VM name.
6. `startVM`: starts the VM and waits until LXD reports it running.

Deprovision deletes the VM, then deletes the provider's images that no VM uses and
that are older than one hour.

### Safety

The provider only stops or deletes VMs that carry its markers
(`user.omni.provider-id` and `user.omni.request-id`). An LXD certificate restricted
to a project can still reach every instance in that project, for example
`omni-server` in `ops`; the markers keep the provider away from them. Image cleanup
only deletes images with the `omni.provider-id` property.

If a VM with the request's name exists without the markers, the request fails with
an error and the VM is not changed. With `name_prefix`, the provider picks the next
free number instead.

### VM names

When `name_prefix` is set, `createVM` lists all instances in the project and picks
`<name_prefix>-<n>` with the lowest `n` (1 or more) that no instance uses:

- Every instance counts, including containers and instances without the markers.
  The provider never uses or adopts a VM that it did not create.
- A deleted VM frees its number, and the next request uses it again.
- After a retry, the request keeps its stored name. The number does not change.
- Concurrent requests can pick the same number. If the create fails because another
  instance has the name, the provider clears the stored name and picks the next free
  number. If the instance with that name belongs to the same request, the provider
  uses it as the created VM.

The hostname patch uses the VM name, so the Kubernetes node name is the same as the
LXD instance name.

### Limits

- `amd64` only.
- The join token is in the image's kernel command line. When Omni's join token
  changes, the schematic changes and the next request imports a new image.
- Extensions from the cluster are not in the first-boot image: Omni does not copy
  them into machine requests. Omni installs them after allocation, which costs one
  extra reboot per node.

## Setup

These steps change Omni and LXD state. Run them yourself.

### 1. Create the provider in Omni

```bash
omnictl infraprovider create lxd
```

The command prints `OMNI_ENDPOINT` and `OMNI_SERVICE_ACCOUNT_KEY`. Store the key
securely; Omni shows it only once. The provider ID (`lxd`) must match `--id`.

### 2. Create a restricted LXD client certificate

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -nodes \
  -keyout lxd-client.key -out lxd-client.crt -days 3650 \
  -subj "/CN=omni-infra-provider-lxd"

lxc config trust add microcloud: lxd-client.crt \
  --name omni-infra-provider-lxd --restricted --projects ops
```

Add more projects later with `lxc config trust edit`. The certificate has full
control of these projects. In a project with `features.images=false`, it also
controls the images of the `default` project.

### 3. Get the LXD server certificate

All cluster members share one certificate. The provider pins it, so the LXD URL can
be any address the cluster listens on.

```bash
lxc query microcloud:/1.0 | jq -r .environment.certificate > lxd-server.crt
```

### 4. Choose the LXD URL

On `omni-server` the recommended URL is the `lxdbr0` gateway,
`https://10.160.238.1:8443`: it is the local member on every node and does not
depend on the tailnet. Check that it is reachable:

```bash
lxc exec omni-server --project ops -- curl -sk https://10.160.238.1:8443/1.0
```

The response is JSON with `"auth":"untrusted"` (curl sends no client certificate).

### 5. Run the provider

The image runs as uid 65532, so the mounted files must be readable by that uid.

```bash
podman run -d --name omni-infra-provider-lxd --network host \
  -e OMNI_ENDPOINT=http://127.0.0.1:8080 \
  -e OMNI_SERVICE_ACCOUNT_KEY_FILE=/run/secrets/omni-key \
  -e LXD_URL=https://10.160.238.1:8443 \
  -e LXD_CLIENT_CERT_FILE=/run/secrets/lxd-client.crt \
  -e LXD_CLIENT_KEY_FILE=/run/secrets/lxd-client.key \
  -e LXD_SERVER_CERT_FILE=/run/secrets/lxd-server.crt \
  -e LXD_PROJECTS=ops \
  -v /var/lib/omni-infra-provider-lxd:/run/secrets:ro \
  ghcr.io/danielboothcloud/omni-infra-provider-lxd:v0.1.0
```

At startup the provider checks that LXD trusts its certificate and that it can read
every allowed project. It then reports the same check to Omni every 30 seconds.

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `--omni-api-endpoint` | `OMNI_ENDPOINT` | | Omni API. `http://` uses plaintext gRPC. |
| | `OMNI_SERVICE_ACCOUNT_KEY` | | Infra provider key. Environment only, never a flag. |
| `--omni-service-account-key-file` | `OMNI_SERVICE_ACCOUNT_KEY_FILE` | | File with the key, used before the variable. |
| `--id` | `PROVIDER_ID` | `lxd` | Infra provider ID. |
| `--lxd-url` | `LXD_URL` | | LXD API URL. |
| `--lxd-client-cert` | `LXD_CLIENT_CERT_FILE` | | Client certificate file. |
| `--lxd-client-key` | `LXD_CLIENT_KEY_FILE` | | Client key file. |
| `--lxd-server-cert` | `LXD_SERVER_CERT_FILE` | | Server certificate to pin. Required. |
| `--lxd-projects` | `LXD_PROJECTS` | | Allowed projects, comma-separated. Required. |
| `--concurrency` | | `4` | Requests handled in parallel. |
| `--health-check-interval` | | `30s` | Health check interval. |
| `--debug` | | `false` | Debug logging. |

### 6. Create a machine class

| Field | Required | Meaning |
| --- | --- | --- |
| `project` | yes | LXD project. Must be in `--lxd-projects`. |
| `cpu` | yes | vCPUs (`limits.cpu`). |
| `memory` | yes | MiB (`limits.memory`), at least 2048. |
| `disk_size` | yes | Root disk in GiB, at least 10. |
| `storage_pool` | no | Root disk pool. Default `default`. |
| `network` | no | Managed network for `eth0`. Default: the profiles' NIC. |
| `target` | no | Cluster member or `@group`. Default: LXD picks. |
| `profiles` | no | Profiles in order. Default `[default]`. |
| `name_prefix` | no | Names VMs `<name_prefix>-<n>` with the lowest free `n`. Lower-case letters, digits and hyphens, at most 58 characters. Default: the request ID. |

```yaml
metadata:
  namespace: default
  type: MachineClasses.omni.sidero.dev
  id: ops-worker
spec:
  autoprovision:
    providerid: lxd
    providerdata: |
      project: ops
      network: ops-ovn
      cpu: 3
      memory: 12288
      disk_size: 30
      name_prefix: ops-worker
```

The VMs of this class are `ops-worker-1`, `ops-worker-2` and `ops-worker-3`. Remove
`name_prefix` to name them after the request IDs.

```bash
omnictl apply -f machine-class.yaml
```

Use it in a cluster template:

```yaml
kind: Workers
machineClass:
  name: ops-worker
  size: 3
```

Every VM gets `boot.mode=uefi-nosecureboot` (the Talos bootloader is not signed
with keys the LXD firmware trusts), `migration.stateful=false` and
`boot.autostart=true`.

## Development

Tool versions are in `mise.toml`.

```bash
mise install
mise run generate   # regenerate api/specs after a .proto change
mise run test       # go test -race ./...
mise run lint       # golangci-lint and jactionlint
mise run build      # linux/amd64 binary in dist/
```

The tests run the real Omni provision controller on an in-memory state against a
fake LXD client (`internal/lxd/lxdtest`).

CI builds `ghcr.io/danielboothcloud/omni-infra-provider-lxd`. A `v*` tag publishes
that tag; pushes to `main` and `develop` publish `sha-<commit>`.

## License

MIT
