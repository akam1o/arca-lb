# arca-lb bare-metal / VM package

This archive contains Linux amd64 binaries, a systemd unit and an example
configuration for deploying arca-lb outside Kubernetes.

- `arcalb-controller-<version>-linux-amd64.tar.gz` contains
  `arcalb-controller-v2`, `arcalbctl`, `arcalb-controller.service` and
  `controller.yaml.example`.
- `arcalb-agent-<version>-linux-amd64.tar.gz` contains `arcalb-agent`,
  `arcalb-agent.service` and `agent.yaml.example`.

## Quick install

Prerequisites:

- Controller: a dedicated external etcd (or MySQL/PostgreSQL), a server
  certificate and a client CA for mTLS, and a management client certificate.
- Agent: VPP with `/run/vpp/api.sock` and `/run/vpp/cli.sock`, FRR with
  `/usr/bin/vtysh` and `/run/frr/*.vty`, and a client certificate signed by the
  Controller's client CA.

Extract the archive and run the installer as root:

```bash
mkdir -p /tmp/arcalb-controller
tar -xzf arcalb-controller-<version>-linux-amd64.tar.gz -C /tmp/arcalb-controller
sudo /tmp/arcalb-controller/install.sh --no-start
sudoedit /etc/arca-lb/controller.yaml
sudo systemctl start arcalb-controller
```

```bash
mkdir -p /tmp/arcalb-agent
tar -xzf arcalb-agent-<version>-linux-amd64.tar.gz -C /tmp/arcalb-agent
sudo /tmp/arcalb-agent/install.sh --no-start
sudoedit /etc/arca-lb/agent.yaml
sudo systemctl start arcalb-agent
```

Installers preserve existing `/etc/arca-lb/*.yaml` files on upgrade. Install
certificates under `/etc/arca-lb/controller/` or `/etc/arca-lb/agent/` with
group `arcalb` and mode `0640` for certificates and `0640` or `0600` for keys
readable by the service user. The unit runs as the unprivileged `arcalb` user;
the Agent unit grants only `CAP_DAC_OVERRIDE` (for root/vpp/frr sockets) and
`CAP_NET_RAW` (ICMP health checks).

Startup order is external storage, then Controller, then VPP/FRR, then Agent.
See `docs/bare-metal-vm.md` in the arca-lb repository for full prerequisites,
`arcalbctl` examples, upgrade/rollback and verification procedures.

Operational commands:

- Rotate an Agent certificate by replacing its certificate/key with a new
  certificate using the same identity and restarting `arcalb-agent`; the
  Controller keeps the UUID and rejects the previous fingerprint.
- Retire a node credential permanently with
  `arcalbctl agent revoke --uuid <agent-uuid> --reason "node retired"`.
- Back up external storage with its native tools, restore into a separate
  environment, and run `arcalbctl restore reconcile` before resuming
  distribution. See `docs/backup-restore.md`, `docs/agent-certificates.md` and
  `docs/compatibility.md`.

Diagnostic and artifact verification commands:

- Validate configuration before startup with
  `arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml`
  or `--agent-config /etc/arca-lb/agent.yaml`; errors identify the field and
  redact secrets.
- Check Controller connectivity, certificates, Agent sync and VIP revisions
  with `arcalbctl doctor` and `arcalbctl vip list --status`.
- Collect systemd diagnostics with `scripts/collect-diagnostics.sh --mode systemd`
  from the arca-lb repository (not bundled inside the package tarball).
- Verify release artifacts before installing: check the signed
  `arcalb-<version>-checksums.txt` with `cosign verify-blob` and
  `sha256sum -c`, and verify Operator/Controller/Agent image signatures with
  `cosign verify`. See `docs/security.md`, `docs/quickstart-systemd.md` and
  `docs/quickstart-kubernetes.md`.
