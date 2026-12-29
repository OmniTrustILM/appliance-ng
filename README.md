# appliance-ng

A turnkey ILM appliance built on Talos Linux. This repository holds the tooling that
builds the appliance image and the Appliance Manager, the REST API and web console that set up and run it.

## First boot

Use a trusted network segment for the first boot. Until setup has installed the node, the Talos maintenance API on
port 50000 accepts a machine configuration from anyone who can reach it, without credentials. This release has no way
to lock it. The setup wizard on port 8443 is protected only by the setup code and the certificate check below.

A virtual machine needs a random number source at every boot. Without one the boot stops after `executing /sbin/init`
with `crypto/rand: blocked for 60 seconds waiting to read random data from the kernel`. Before the first start, add a
virtio random number device (QEMU: `-device virtio-rng-pci`; Proxmox: VirtIO RNG; UTM: RNG Device). If the hypervisor
does not offer one, add a virtual TPM 2.0 instead (VirtualBox: TPM version 2.0 in the system settings).

1. Boot the ISO or disk image. The node takes an address from DHCP; without DHCP, set one as described below.
2. Switch to the first virtual console (Alt+F1 on a keyboard, or the VM's console) and read three lines:

   ```text
   Open https://<address>:8443/appliance/setup/
   Certificate SHA-256 <fingerprint>
   Setup code XXXXX-XXXXX
   ```

3. Open the address in a browser. The setup service uses a self-signed certificate, so the browser warns. Compare the
   certificate's SHA-256 fingerprint with the one on the console before you continue.
4. Enter the setup code. Letters may be lower case and the dash is optional. After five wrong attempts the code locks
   for a minute; each further wrong attempt doubles the lock, up to an hour.

The code is 10 characters from `23456789ABCDEFGHJKLMNPQRSTUVWXYZ`, new on every first boot, and is shown nowhere else.

### Network without DHCP

Without a DHCP server the first console says that the node waits for an address. Set one on the Talos dashboard:

1. Switch to the second virtual console (Alt+F2) and press F3 for the network settings.
2. Enter the DNS servers, choose the interface, set the mode to Static and enter the address with its prefix length,
   such as `192.0.2.10/24`, and the gateway. Tab moves to the next field, Enter opens a list and chooses from it.
3. Move to Save and press Enter. The summary (F1) shows the address, and the first console (Alt+F1) shows the setup
   lines with it.

In the wizard's node settings choose **Use a static address**: the address and gateway from the dashboard fill in, so
keep them. The node keeps the dashboard's setting after it installs, next to the wizard's, so do not enter another
address in the wizard. A gateway changed later on the Node page joins the dashboard's gateway instead of replacing it.
A fresh node for a cluster needs its address the same way before you add it. VLANs and bonds were not tested.

### Preset setup code

A hypervisor can set the code instead, for unattended provisioning and for tests. Add an SMBIOS type 11 (OEM strings)
entry with the SHA-256 of the code, as 64 hexadecimal characters:

```text
io.otilm.appliance.setup-code-sha256=<sha256 of the code>
```

QEMU: `-smbios type=11,value=io.otilm.appliance.setup-code-sha256=<hash>`. The appliance then does not generate a code
and the console says that the code is preset. An entry that is not 64 hexadecimal characters is ignored and the
appliance generates a code.

Hash the code in upper case without dashes or spaces: the appliance compares the hash of what you type after
removing dashes and spaces and converting ASCII letters to upper case. The appliance cannot judge the strength of a
preset code, and the same attempt limit applies to it. Use at least 128 bits of entropy, for example 32 random
characters from the alphabet above. Anyone who controls the hypervisor can read the setting.

## Setup wizard

Setup has two parts.

**Part 1** runs on port 8443 before the node is installed:

1. **Setup code**, as above.
2. **Administrator**: a user name, a password and an authenticator app. The password needs at least 12 characters, must
   not be one of the 10,000 most common passwords and must not contain the user name. Scan the QR code, or type the
   secret, and confirm with a code. The secret is shown only once. Passkeys are not offered, because browsers refuse
   them on an IP address with an untrusted certificate.
3. **Node settings**: a fully qualified host name such as `ilm.example.com`, an IPv4 address (a static address with
   gateway, or the address from DHCP; reserve it in the DHCP server), DNS servers, NTP servers and an optional proxy.
4. **Review**, then apply. The node installs and reboots. Reload the page after about five minutes, at the static
   address if you chose one.

**Part 2** runs in the console after you sign in with the user name, password and authenticator code:

1. The **ILM host name**, which defaults to the node's host name.
2. The **certificate**. The appliance issues it from a built-in certificate authority. Download its root certificate
   and import it where clients should trust ILM. You can upload your own certificate later.
3. The **components** to install with ILM.
4. **Mail**, which you can skip.
5. **Review**, then watch the progress. The page refreshes every five seconds.

You can change the answers of part 2 until the first time ILM reports available. Once the manager runs, the console's
`/appliance/setup/` address goes to the sign-in page.

When ILM is ready, the last page shows its address, `https://<ILM host name>/`, and hands out the ILM administrator
credential once: a PKCS#12 client certificate protected by a password you choose (same rules as a console password).
The appliance does not keep the password and cannot hand the file out a second time for the same certificate. The
console itself uses no client certificate.

## Console

The console is at `https://<host name or node address>:8443/appliance/`; other addresses on port 8443 lead there.
Sign in with your user name, password and the 6-digit authenticator code (the code of the previous and next 30 seconds
is also accepted, for clock drift). Five
failed sign-ins for a user from one address within 15 minutes block that user at that address for 15 minutes; sign-in
from other addresses stays open. 20 sign-in attempts from one address within 15 minutes, successful or not, block the
address for 15 minutes. After five failed sign-ins for a user from any address, every sign-in for that user waits 2
seconds after the user's last attempt. An IPv6 address counts with the other addresses of its /64.
A session ends after 30 minutes without activity or after 8 hours, and when the manager restarts.

The console shows the state of the appliance on its start page, the settings below, a system page and the audit log.
The audit log lists every change with the user, the time, the action and the settings changed, never their values. It
is kept as `audit.log` in `/var/mnt/data/appliance` on the node, rotated at 10 MB, 10 files kept.
Its "Export" button downloads a range of days (see Troubleshooting).

When a change needs a restart, the start page and the system page say so. Restart or shut down the node from the system
page; on a cluster with several voting nodes, from the Cluster page (see Clusters).

## Settings

| Page | Setting | What it does | Reboot needed |
|---|---|---|---|
| Node | Gateway | Default route of the node (static address only) | No |
| Node | DNS servers | Resolvers of the node | No |
| Node | NTP servers | Time servers of the node | No |
| Node | HTTP and HTTPS proxy, hosts that bypass it | Proxy for the node's image pulls and for ILM | Yes, for the node; the console offers the restart |
| Certificate | Upload, signing request, built-in | Certificate that the console and ILM serve; both switch within about a minute | No |
| Trusted CAs | Add or remove CA certificates | CAs that ILM and the node trust, for example a private image registry | Yes, for the node |
| Registries | Host, user name, password | Credentials for private image registries | No |
| Components | ILM host name, components | The public name of ILM and the connectors installed with it | No |
| Components | CBOM repository, its store on the appliance or an external S3 bucket | Where ILM keeps CBOMs; turned off, the CBOMs stored on the appliance are kept and still backed up | No |
| Mail | Server, port, security, from, credentials | Mail server that ILM sends notifications through; a button sends a test mail | No |
| System | Restart, shut down | Restarts or shuts down the node after confirmation | n/a |

The certificate must cover the host names of the node and of ILM. Add the node's IP address to it if you want to reach
the console by address without a warning. A signing request creates a key on the appliance and downloads the request;
you upload the signed certificate later. Going back to the built-in certificate is one button.

## Disk

The disk needs at least 50 GB. The node keeps up to 24 GiB for its own use and 8 GiB for the image cache; the data
volume takes the rest and holds the database, the CBOM store, the local backups and the audit log. Size the disk for
your data: a disk enlarged later grows the data volume at the next boot.

If the machine has a second empty disk of at least 20 GB at installation, the data volume goes there instead and the
system disk keeps only the node. USB disks are never chosen; with several, the largest is used. Keep that disk
attached: the node does not start the data volume without it.

The dashboard shows the data volume's size and free space and warns when less than a fifth is free.

## Recovery kit

The recovery kit is one file, encrypted with a passphrase you choose when you issue it on the Recovery kit page. It
holds the private key the backups are encrypted to, a break-glass kubeconfig with the `cluster-admin` role, a
talosconfig with the `os:admin` role valid for one year, and the appliance's identity. The appliance keeps only the
public key, so neither it nor anyone else can open a backup without the kit. Store the kit and its passphrase apart.

Backups start once you confirm that the kit is stored; until then sign-in asks for it. The dashboard warns 30 days
before the kit's talosconfig expires.

- **Issue again** with the current kit and its passphrase: same backup key, a new passphrase and new break-glass
  credentials. The earlier kubeconfig stops working; the earlier talosconfig stays valid until it expires.
- **Replace** a lost kit: a new backup key and new break-glass credentials. Backups made before can only be opened
  with the lost kit, so take a new backup right away.

## Backups

A backup is one file, `<host>-<UTC time>-<appliance version>.ilmbackup`, encrypted to the kit's backup key. It holds
the appliance's settings and secrets, the console accounts, the ILM secrets, a `pg_dump` of the ILM database and the
objects of the CBOM store on the appliance. It does not hold the node's own keys, the message broker's queues or the
audit log.

The Backups page backs up now, lists the last three backups kept on the data volume and downloads them. A backup is
refused while less than twice the size of the last one is free. Targets receive a copy on their own schedule:

| Target | Settings |
|---|---|
| S3 | Endpoint, bucket, prefix, region, access key, secret key, optional CA |
| SFTP | Host, port, path, user, password or private key; the page shows the server's host key to accept |
| NFS | Server, export, path, version (4.1 by default); the export must be writable by uid and gid 65532 |

Each target has a schedule (cron, `0 2 * * *` by default, in a time zone you choose) and a retention (14 backups by
default; only this appliance's backups are deleted). A Test button writes, reads back and deletes a small file. The
proxy applies to S3 and SFTP. The dashboard shows each target's last copy and error, and warns when a target had no
copy for twice its interval or when the last restore test is more than 90 days old. The Backups page records a restore
test done on another appliance, which clears the reminder.

An external database is dumped when the appliance reaches it; otherwise the backup holds the settings only and says
so. An external S3 store for CBOMs is yours to back up.

## Restore

**Onto a fresh appliance**, which also tests your backups: choose "Restore from a backup" in wizard part 1, answer it
as for a new appliance and, after the reboot, sign in. The restore page takes the backup, uploaded or fetched from a
target you enter there, and the recovery kit with its passphrase. It verifies the whole backup and shows what it
holds. The backup's ILM version must be the one in the image.

- **Rename:** the ILM host name defaults to the backup's; enter another to restore ILM under a new name. The built-in
  CA issues the certificate for the new names; an uploaded certificate is kept, and the console warns if it does not
  cover them.
- **Services:** keep the backup's database, messaging and identity provider, or choose managed or external ones; the
  database dump loads into either. The dump replaces the content of an external database, which the summary names: to
  test a backup while the appliance it comes from still runs, choose another database, and another broker or virtual
  host.
- **Accounts:** the backup's console accounts are added and the administrator of part 1 is kept; an account of the
  same name is the backup's.

When the restore is done, issue the recovery kit again from the backup's kit, as the console asks. The restore counts
as the last restore test. A restore that stopped, for example after a manager restart, is resumed with the kit;
backups stay refused until a restore is done.

**In place:** the Backups page restores a local backup of the running ILM version onto this appliance. Everything
since the backup is lost, including CBOMs stored since. The settings, secrets, ILM data and console accounts become
the backup's, except the node settings, the recovery kit, the administrator who starts the restore, and the database,
messaging and identity provider this appliance uses with their credentials. The ILM host name stays this appliance's.

## Cluster access

The Cluster access page issues a kubeconfig for the cluster's API server on port 6443 of the node, or of the cluster
address once one is set, with the `view` or `cluster-admin` role, valid for 1 to 24 hours or long-lived with a name for
automation, and revokes it. It also issues a talosconfig for the Talos API on port 50000 with the `os:reader` or
`os:admin` role, valid for 1 to 8 hours, listing every voting node; a talosconfig cannot be revoked and is listed until
it expires. The appliance keeps neither file. Every issue and revocation is in the audit log.

## Clusters

Several appliances can form one cluster that keeps ILM and the console running when a node fails or is updated. The
settings are cluster-wide and applied to every node. The Cluster page shows the cluster address and, per node, its
role, state, versions, size, free space and tags, which node holds the cluster address, the manager leader and the
database primary, and whether the node's copy of the manager's files is current. Adding nodes, changing the cluster
address and node actions run one at a time, and not while a backup, a restore or an update runs.

### Cluster address

Set the cluster address on the Cluster page before you add nodes. Clients reach ILM, the console and the Kubernetes API
through it, whichever node is down. Choose one of:

- **Virtual address**: two free IPv4 addresses in the voting nodes' network, neither a node's own. The cluster address
  serves ILM on 443 and the API servers on 6443; the console address serves the console on 8443. A voting node
  announces each and another takes over when it goes down. Point the ILM host name at the cluster address and the
  console's host name at the console address in DNS; ILM and the console cannot share a host name.
- **External name**, for routed networks: the DNS name of your load balancer or round-robin DNS, pointed at the voting
  nodes on 443, 8443 and 6443; workers serve none of them. An IP address is refused as the name. Optionally give the
  name's address, and the nodes resolve the name to it. How fast clients move off a lost node is up to the load
  balancer.

The change restarts the API servers once, for about 40 seconds, and is refused while a voting node is down or its etcd
member is unhealthy. The nodes' own addresses keep answering, so nothing breaks before DNS changes. The built-in
certificate covers the cluster and console addresses or the name; an uploaded certificate that does not is warned
about. When the cluster address or the voting nodes change, the Cluster page asks you to issue the recovery kit again,
so that its break-glass access points at the cluster.

### Adding nodes

1. Boot a fresh appliance on the same network and do not set it up. Its console shows its setup address, certificate
   fingerprint and setup code.
2. On the Cluster page choose **Add node** and enter the setup address. Compare the fingerprint the dialog shows with
   the one on the node's console, confirm it and enter the setup code. The code is sent only over a connection to the
   confirmed certificate.
3. Check the node's CPU, memory and disks; the dialog warns when the node is smaller than the smallest voting node.
   Enter a fully qualified host name, a static address with its gateway (or none, to keep the DHCP address; reserve
   it in the DHCP server) and the node's tags.
4. Add more nodes in the same dialog if you like; they join one after another. The dialog follows each join.

Adding is refused without a cluster address, while a voting node is not ready or an etcd member is not a healthy voting
node, and beyond 7 nodes. The new node must run the cluster's CPU architecture. Its release decides the medium:

- **The cluster's release**: the ISO or the disk image.
- **Another release**: only the ISO, which installs the cluster's release, and only once a system bundle of the
  cluster's release has been loaded, which puts its installer in the cluster's registry. A preinstalled disk image of
  another release is refused. The refusal names the release to boot.

A node whose join failed after it took its configuration no longer waits in setup: reset or reinstall it, then add it
again.

### Roles

The first node and the next two are **voting nodes**: they run etcd, the API server, the manager and the copies of
the database, the message broker and Keycloak. Further nodes join as **workers**: they run ILM and connectors, hold
no platform data and run no manager. A cluster has at most 7 nodes. The role is not chosen: a node that joins while
the cluster has fewer than three voting nodes is a voting node, so a replacement for a lost voting node is one too.

When the third voting node is ready, the platform is resized to three copies of the database, the broker and its
connection pooler and two of Keycloak, one per voting node. This interrupts ILM for about a minute; the dialog says
so. The database then commits each write to a standby on another node before it acknowledges it.

**Two voting nodes are a stopover.** Losing either stops etcd, and with it the cluster, until it is back. The Cluster
page warns while the cluster has two voting nodes, and the dialog says so before the second one joins. Add the third.

### Tags

Tags are short names that place connectors on nodes: up to 8 per node, of lowercase letters, digits and dashes. Edit
them on the Cluster page at any time. On the Components page, a connector's tag runs it only on the nodes with that
tag; without a tag it runs anywhere. The page warns when no node has the tag, so the connector cannot start, and when
only one node has it, so the connector stops while that node is down. A connector moves when the nodes' tags change.
The platform's own components cannot be placed.

### Node actions

The Cluster page offers these actions per node, each confirmed and audited. Each is refused while another long
operation runs and when it would leave fewer healthy voting nodes than the etcd majority.

| Action | What it does |
|---|---|
| Drain | Moves the database primary off the node if it is there, stops new pods on the node and evicts its pods. A disruption budget can hold the drain for up to 10 minutes. The node stays in maintenance until **Undrain**. |
| Reboot, Shut down | A voting node is drained first, unless it is in maintenance or the only voting node. **Shut down cluster** stops the workers, then the voting nodes. |
| Remove | Drains the node, moves its platform copies away, removes its etcd member, resets the node, which wipes its disks and returns it to setup, and deletes it from the cluster. This cannot be undone. |
| Replace | For a node that is down and will not come back: removes its etcd member and Kubernetes node without reaching it, deletes its platform copies, then opens Add node with its host name, address and tags. |

- Removing a voting node from three shrinks the platform, which interrupts ILM for a few minutes. Removing down to two
  voting nodes or one warns that the cluster is no longer fault tolerant.
- Remove and Replace are refused for the node that holds the only database instance, as with fewer than three voting
  nodes, since it cannot move; remove the other node instead.
- Remove and Replace are refused for the node that holds the volume of the CBOM store on the appliance, which would be
  lost with it. Take a backup and switch the CBOM repository to external storage first.
- Replace is refused for a node that is running; remove it instead.
- After a voting node is replaced, every other node action is refused until its replacement has joined, except
  removing a node that is not part of the cluster, such as a replacement whose join stalled.

### Failures

With three voting nodes, the cluster survives the loss of any one node:

- **Planned work** (drain, reboot, removal of a healthy node, rolling update): no run of failed ILM requests lasts
  longer than 10 seconds, failures add up to at most 30 seconds per node, and the console is back within 30 seconds of
  a change of manager leader.
- **Hard loss of a voting node** (power or network gone): ILM answers again within 60 seconds and the console within
  30 seconds; no acknowledged ILM write is lost.

The console's sessions live with the manager leader: after the leader changes, sign in again. The lost node's
database, broker and Keycloak copies wait until it is back or replaced. A connector whose tag only the lost node has
stops. Bring the node back, or replace it.

With one or two voting nodes, losing a voting node stops the cluster until the node is back.

**Losing the majority** (two of three voting nodes, or one of two) stops the cluster until enough of them are back.
If they cannot come back, restore the last backup onto a fresh appliance (see Restore), set the cluster address and add
the nodes again. A restore always lands on one
node and keeps no cluster address; data changed since the backup is lost.

## External services

Wizard part 2 and the Components page choose, for each of these, the managed one installed with ILM or an external
one. A test button checks an external one before you save. Switching between managed and external after setup moves
data: take a backup, set up a fresh appliance and choose the new service on the restore page. A restore loads the
backup's database dump into an external database and replaces its content.

- **Database:** PostgreSQL host, port, database, user and password. The TLS mode is `disable`, `require` or
  `verify-full` with the CA of the server's certificate; left unset, the drivers use TLS when the server offers it
  without verifying it. ILM's core and scheduler apply the mode; ILM's auth service and Keycloak encrypt when the
  server offers TLS but never verify its certificate, so make the server accept only TLS.
- **Messaging:** RabbitMQ host, port, virtual host, user and password. With TLS, ILM connects with AMQPS to the
  broker's TLS port, given as the port, and verifies the broker against the CA.
- **Identity:** an OpenID Connect provider with its issuer, client ID, client secret, scopes and optional audiences;
  no Keycloak is installed. Without audiences ILM accepts every token the issuer signs, whatever client it was issued
  for. Signing in to ILM with the administrator certificate keeps working whatever the provider does.

The manager writes the provider and the CBOM repository's address into ILM's settings with its own ILM administrator
certificate, registered once by the manager and kept in the Secret `appliance-ilm-identity`; the dashboard reports the
outcome as `ILMSettingsApplied`. If the manager's user is deleted in ILM, delete that Secret and the manager registers
again.

The same pages install ILM's utils service or leave it out.

## CBOM repository

The CBOM repository keeps the CBOMs ILM stores, either in an S3 store on the data volume or in an external S3 bucket
(endpoint, bucket, region, access key, secret key, optional CA). ILM reaches it inside the cluster at
`http://cbom-repository-service.ilm.svc:8080`; it is not published, because it has no authentication of its own.
Turned off, the repository is removed while the store on the appliance keeps running with its CBOMs.

## Updates

The Updates page lists the releases the appliance can install. **Check for updates** asks the online repository,
`ghcr.io/omnitrustilm/appliance-ng`; a failed check names the reason. Without internet access, upload a bundle file
(see Offline update file under Releases). The manager verifies the signature, the architecture and the compatibility
with what runs, and loads nothing that fails. Loaded bundles are listed with the reason when one cannot be installed
yet, for example because an earlier release must be installed first. An upload, a load or an update is refused while
the data volume has too little free space (twice the bundle's size or more), and while a backup, a restore, another
update, an addition of nodes, a cluster address change or a node action runs.

**Platform update** changes the ILM version. It takes a backup to every target first, pins it and then installs the
bundle's ILM operator and switches ILM to the new version.

**Roll back** undoes the last platform update. It needs the pinned backup taken before the update, the platform bundle
that ran before, and the recovery kit with its passphrase; it restores the backup, so data changed since is lost. It is
refused when the update installed a newer ILM operator (an operator is never downgraded), when the platform uses an
external database, when the update failed before it asked for the new ILM version, and when the backup or the previous
bundle is gone. The refusal names the reason; the way back is then to restore the backup onto a fresh appliance.

**System update** changes the manager, Talos, Kubernetes and the add-ons. On a single node, expect about 10 minutes of
downtime: the manager restarts, then the node reboots. The Updates page waits for the appliance and asks to sign in
again once it is back; ILM needs a few minutes more. After the reboot a health check runs, and if the node is not
healthy, Talos is rolled back automatically. The passed health check is the point of no return: Kubernetes is upgraded
next and never downgraded, and the only way back is to restore the backup onto a fresh appliance of the previous
release.

On a cluster, the update goes node by node, and with three voting nodes ILM stays available within the planned-work
bar (see Clusters). It is refused while a node is not ready, a voting node's etcd member is unhealthy, or a database
instance or broker member is not ready, which includes the members pinned to a node in maintenance: the update waits
for them, then refuses, so take such a node out of maintenance first. After the backup, the bundle is copied to every voting node and the new
manager rolls out one voting node at a time. Then Talos is updated on the workers first, then on the voting nodes, the
leader's node last; when it reboots, another manager leads and goes on. For each node, the update:

1. waits until every node serves and every database instance and broker member is ready, and, with three voting
   nodes, until taking the node out keeps the etcd majority;
2. drains the node, moving the database primary off it first. Below three voting nodes the database has a single
   instance: it stays on the node through the drain, with any pod whose disruption budget allows no eviction, and
   stops with the reboot;
3. installs the new Talos and, once taking the node out keeps the etcd majority, reboots it, again every 5 minutes
   while it does not come back;
4. checks the node within 10 minutes: it runs the new Talos, is ready, its etcd member is healthy, its per-node
   services are ready, the platform is ready and, on a voting node, the console answers on it;
5. undrains the node. A node you put in maintenance stays drained.

The Updates page shows each node's step. If a node fails its drain, or is not installed, rebooted and checked within
its 10 minutes, the nodes updated before it, and the node itself if it runs the new Talos, are rolled back to the
previous Talos in reverse order, each drained once every database instance and broker member is ready again, checked
and undrained again; then the previous manager takes the update back and fails it. A rollback stops, without
rebooting the next node, and fails the update when rolling that node back would leave the etcd members below their
majority, when a database instance or broker member does not get ready again, or when the node cannot be drained.
Some nodes then run the new Talos: once every node is back, install the release again from the Updates page and the
rollback goes on. The point of no return is when every node has passed its check: Kubernetes then moves each
control-plane component on every voting node, then the kubelets, the workers' last, and the add-ons follow, as on a
single node. Until then, a failed update that was not taken back keeps the add-ons of the previous release.

If a node is down when its turn comes, the update waits up to 10 minutes for it, then fails without rolling anything
back. Once the node is back, install the release again from the Updates page: the update goes on from that node. If
it does not come back, remove or replace it, then install the release again: the update goes on without it, and also
updates a node added since, or one replaced after its update. With
two voting nodes, etcd stops while each of them reboots, and with it the cluster, ILM and the console, as on a single
node; the confirmation says so.

- If the new manager never starts, power-cycle the node. The previous manager comes back and fails the update after
  15 minutes.
- If an update installed Talos but could not reboot the node, the update fails and says so: the next reboot starts the
  new Talos without the health check.
- A system update that failed past the point of no return, at the Kubernetes or add-ons step, can be installed again
  from the Updates page: it goes on from the step it failed at.
- If the node boots the previous Talos after the health check passed, through a manual rollback or a firmware
  fallback, the previous manager runs no step and keeps the add-ons held, also once the update ended and after later
  platform updates, so that it never applies its add-ons on the upgraded Kubernetes. A power cycle into the new Talos lets the update
  finish or the appliance run again; otherwise contact support.
- A system update moves Kubernetes by at most one minor version; a bundle that skips one is refused.
- After a system update the node keeps the image cache of the release it was installed with. Images it needs before
  the registry is up come from the node's container store.
- A finished system update replaces the record of an earlier platform update, which can then no longer be rolled
  back.

## Limitations

- A node's host name and address are read-only once it is set up or has joined. To change the public name, change the
  ILM host name and the certificate. The address is part of the node's Kubernetes and etcd certificates and
  configuration, so it cannot change in place. To move a single appliance to another address, take a backup, set up a
  fresh appliance at the new address and restore the backup onto it (see Restore). On a cluster, set the cluster
  address first, then remove the node and add it again at its new address.
- On a cluster, the Node page changes the gateway of the first node only; the other nodes keep the gateway they joined
  with.
- Updates are installed one at a time, from a signed bundle; there is no downgrade.
- Connectors that implement only the v1 connector interface, such as ejbca-ng-connector 1.13.0 and
  x509-compliance-provider 1.3.1, cannot register themselves. The appliance registers them in ILM at the URL the
  Components page shows. Other connectors register on their own and count as ready once ILM records the registration,
  also while it waits for approval.
- Passkeys are not offered; the administrator uses a password and an authenticator app. There is one role.
- The CBOM repository is reachable only by ILM, so ILM's platform settings page shows it as not reachable from the
  browser.

## Troubleshooting

### Where to look first

The start page shows what needs attention. The Components page shows whether each ILM component is ready. The Cluster
page shows the state of every node. Start there before you collect anything.

### Support bundle

The System page has a "Support bundle" card. It collects the appliance's state and logs into one file for OmniTrust
support.

1. Choose how far back the logs go with "Logs of the last": "Last hour", "Last 6 hours", "Last 24 hours" or
   "Everything still kept". The default is the last 24 hours.
2. Leave "Include ILM application logs" on to add all logs of the ILM namespace, including PostgreSQL, RabbitMQ and
   Keycloak. Turn it off if you do not want them in the file.
3. Select "Create bundle". The card shows the step it is on: appliance state, audit log, Kubernetes objects, Talos
   nodes and container logs.
4. Select "Download" when the bundle is ready.

The bundle holds the appliance's state, the audit log, Kubernetes objects, container logs and logs of the Talos nodes.
It never holds Secrets, the recovery kit or disk keys. Passwords, keys and tokens found in logs are replaced with
`<redacted>`. The scrubber errs on the side of removing too much: after a value whose end it cannot tell, such as an
unclosed quote or bracket, the rest of that log shows as `<redacted>`. The file is a `.tar.gz`; you can open it and
read it before you send it.

Each log is cut to its newest 10 MB. The bundle holds at most 200 MB before compression: the appliance state, the
audit log, the Kubernetes objects and the state and logs of the Talos nodes are collected first, and the container
logs fill what remains, the most recently active pods first. Every cut is recorded in `manifest.json` in the bundle.

If the release carries an OmniTrust support key, the card also offers "Encrypt for OmniTrust support". The file is then
a `.tar.gz.age` that only OmniTrust support can open. Without that key the option is not shown.

The appliance keeps one bundle at a time. It deletes the bundle after 24 hours, when you select "Delete", and when you
create a new one. A bundle is not copied to the other nodes of a cluster, so it is not available while another node is
the active manager.
Send the downloaded file to OmniTrust support, for example with your support request.

### Deployment page

The Deployment page shows the platform as a map of its components, each with its state: Traefik, the ILM box with one
row per ILM program (core, auth, scheduler, API gateway, frontend, OPA policies and, with the managed database,
PgBouncer), PostgreSQL, RabbitMQ, Keycloak, the ILM operator and the connectors, including HSM connectors. A list view
shows the same components. A PostgreSQL, RabbitMQ or Keycloak that is external is marked "external". Its state comes
from a probe with the saved settings, run at most once a minute.

Select a component, or a row of the ILM box, to open its panel: the steps it went through (for a connector, up to
registration and approval in ILM), its pods, its recent events, ILM's answer when it refused the registration, and the
last lines of a container's log. The page is read-only. Free text in events, ILM's answer and logs passes through the
same scrubber as the support bundle.

The log shows the newest 200 lines and can show up to 1000. For older lines and more detail, create a support bundle.

Opening a panel is recorded in the audit log as `component-details-view` and reading a log as `component-log-view`. The
audit log never holds the content. Loading the page itself is not recorded.

### Audit export

The audit page has an "Export" button. The dialog "Export audit log" asks for "From" and "To" and a "Format": "JSON
lines" or "CSV". The dates are days in your local time and the end date is included. The default is the last 30 days.

### Debug logging

The Logging page turns on debug logging for a while, per component: "Appliance manager", "ILM" and "Keycloak". ILM is
listed once the platform is chosen, and Keycloak only while the appliance runs its own Keycloak.

1. Choose how long: 15 minutes, 1 hour (the default), 4 hours or 24 hours.
2. Select "Turn on". The row then shows "Debug until" with the time it ends.
3. Select "Turn off now" to end it earlier.

The component returns to its normal level on its own when the time ends, also when the manager restarted meanwhile.
There is no permanent debug level. ILM and Keycloak restart to change their level, which takes about 2 minutes, so the
console asks before it turns them on or off. Keycloak logs its own categories at debug level, not every library. While
any component logs at debug level, the start page says so. A support bundle records which components were at debug
level in `manifest.json`. While a system update or a restore is running, the appliance does not change ILM, so ILM and
Keycloak return to their normal level once it is done.

Debug logs hold more detail than normal logs. The support bundle scrubs them like every other log; `kubectl logs`
shows them as they are.

ILM 2.20 and later log one JSON object per line in the Elastic Common Schema (`ecs`) format, with a stack trace in the
same record as its message.

### Log forwarding

The Logging page's "Log forwarding" card sends the appliance's logs to up to two destinations of your own, such as a
SIEM or a central log system. Select "Add destination" and choose:

- the protocol: Syslog (RFC 5424 over TCP with TLS), OTLP/gRPC or OTLP/HTTP. The endpoint is `host:port` for syslog
  and OTLP/gRPC (`siem.example.com:6514`, `otel.example.com:4317`) and an `https://` URL for OTLP/HTTP;
- "What to send": "Everything" (the default) or "Audit only";
- the "Server CA": the appliance's trusted CAs (the Trusted CAs page and the public CAs), or a CA certificate for this
  destination;
- optionally a client certificate and its key, for mutual TLS;
- for OTLP, the credentials: none, a bearer token, or a user name and password.

TLS is always on. Keys, tokens and passwords are stored in a Secret and never shown again; leave a field empty to keep
the stored value. A key, token or password must be entered again when the protocol or endpoint changes.

"Everything" sends the logs of every container on every node, the logs of the Talos services and the kernel, and the
appliance's audit log. "Audit only" sends the appliance's audit records and ILM's audit records. ILM's audit records
need ILM's audit log output set to console (or all) in ILM's platform settings; ILM does not print the audit records
of its scheduled jobs. Keycloak events are not included. OTLP records carry the appliance's name and version and the
node they come from; syslog records carry the node as their host name.

"Save and test" saves the destination and sends a test record through the collector to it. The row then shows
"Testing…" and "Test delivered", and afterwards "Delivering" with the time of the last delivery, or the collector's
last error. OTLP uses the proxy of the Node page when one is set; syslog always connects directly.

The first destination starts a log collector (the OpenTelemetry Collector) on every node; removing the last one stops
it. While a destination cannot be reached, each node buffers up to 512 MB of records for it on its data volume and
delivers them once the destination is back. When the buffer is full, the newest records for that destination are
dropped and the row shows "Buffer full, newest records dropped" with their number; the other destination is not
affected. Changing a destination's endpoint or "What to send" starts a new buffer and drops what the old one held.
While it runs, the collector reports its counters (no log content) on port 8890 of each node's address, where the
active manager reads them.

Backups do not hold the destinations or their credentials: a restore keeps the destinations the appliance has, and a
new appliance restored from a backup needs them added again.

### When the console is down

Use the recovery kit. Its talosconfig reaches the Talos API on port 50000:

- `talosctl support` collects a bundle of node logs and state.
- `talosctl logs <service>` shows the log of one Talos service.
- `talosctl dmesg` shows the kernel log.

Pass the talosconfig with `--talosconfig`, and the node with `--nodes`. Its kubeconfig reaches the Kubernetes API, for
example `kubectl logs -n <namespace> <pod>`.

### Common problems

| Symptom | Fix |
|---|---|
| A pod is in `ImagePullBackOff` | The node cannot pull the image. Check the Registries page for the credentials, and the Trusted CAs and Node pages for a private registry's CA and the proxy. On an offline appliance, check that the offline update file was installed. |
| A connector is not registered | See the Components page. Connectors that implement only the v1 interface do not register on their own; see Limitations. |
| Certificates fail or the logs show wrong times | The time is not in sync. Check the NTP servers on the Node page. |
| The browser warns that the certificate does not match | The certificate does not cover the names you use. Upload a certificate that covers the node's and ILM's host names on the Certificate page. |

## Build

Prerequisites: Docker with buildx, Go, `qemu-img`, `zstd`, `jq`, `crane` and `talosctl` v1.14.8, the Talos version in
`release.yaml`. A local registry holds the intermediate images:

```bash
docker run -d --name appliance-registry -p 5005:5000 registry:3
make images ARCH=arm64        # or ARCH=amd64; REGISTRY defaults to localhost:5005
```

The ISO, the qcow2 disk image (50 GB) and `SHA256SUMS` are written to `out/<arch>/`.

## Boot test

`make boot-test` boots a built image in QEMU with no route out, answers the setup wizard and waits until the appliance
is ready:

```bash
make boot-test MEDIA=iso ARCH=arm64     # MEDIA=iso|qcow2, ARCH=arm64|amd64
```

The test gives the VM a random setup code as a preset (see First boot), answers wizard part 1 and part 2 with one
connector, and passes when `GET /status` reports `ready` within 25 minutes, the ILM UI answers 200, the console is
healthy and reports the setup complete, the manager applied its ILM settings, the connector is registered with ILM,
the recovery kit opens and works, a backup reaches an SFTP and an S3 server the test runs on the host, cluster access
works, and the serial log holds no key material, setup code, password or TOTP seed. It prints
`PASS <seconds to ready>` or `FAIL <reason>`. The VM gets 4 CPUs, 12 GB of memory and a 50 GB disk; its state,
including `serial.log`, is in `out/boot/<arch>-<media>/`.

With `RESTORE=1` the first VM also creates an ILM group and stores a CBOM in the CBOM repository before the backup. A
second VM then restores that backup under another ILM host name and the test checks, with the first VM's ILM
administrator certificate, that the group and the CBOM are back and that Keycloak accepts the restored client. It
prints `PASS <seconds> restored <seconds>`.

With `LOGSHIP=1` the test runs a TLS syslog and an OTLP/HTTP receiver on the host and adds two log destinations: syslog
with "Everything" and OTLP/HTTP with "Audit only" and a bearer token drawn for the run, both trusting a CA the test
makes. Syslog must receive its test record, a container's, a Talos and an audit record, and OTLP its test record and
audit records only. The test then stops the receivers, makes audit entries, starts them again and waits until those
entries arrive at both, and finally removes both destinations and waits until the collector is gone. No answer, audit
entry or serial log may hold the token. The PASS line ends with `logship <seconds>`.

With `SYSTEM_UPDATE=1` the VM boots the qcow2 of a previous release, installs the system bundle of the checked-out
code from the console and checks that the appliance runs the new versions with its data intact. It then power-cycles
the node and checks that it comes back by itself:

```bash
SYSTEM_UPDATE=1 FROM=test make boot-test MEDIA=qcow2 ARCH=arm64
```

`FROM=test` starts from a build of the current commit stamped `0.0.0-test`; use `FROM=<tag>` once a tag exists. The
test needs `BUNDLE_TEST_KEY` (the public key that both builds trust) and the system bundle made with
`KIND=system test/boot/bundle.sh`; see the comments in `test/boot/run.sh` and `test/boot/previous.sh`. If the host
ports are taken, set `PORT_OFFSET` to move all of them.

With `HSM=softhsm` the test then saves a SoftHSM network profile with a PIN drawn for the run, waits until it is
available with its token `UP` and runs its self test, which generates a key pair on the token and signs with it; no
answer of the HSM API, the audit log or the status may hold the PIN. It prints `PASS <seconds> hsm <seconds>`.
`HSM=yubihsm` does the same with a usb profile on the VM's node, for a YubiHSM 2 the host passes to the VM. It needs
the device's PIN in `YUBIHSM_PIN`, read without echo so that it stays out of the shell history and the log, and with
an empty `IFS` so that spaces at its ends stay part of it:

```bash
IFS= read -rs YUBIHSM_PIN && export YUBIHSM_PIN
USB_HOST=vendorid=0x1050,productid=0x0030 HSM=yubihsm make boot-test MEDIA=iso ARCH=arm64
```

Two checks of the recovery need a person at the host and run only when asked for:

- `HSM_REPLUG=1`: after the first self test the log says `unplug the YubiHSM`. Unplug it, wait for `plug the YubiHSM
  ... in again`, then plug it back in. The manager must recreate the connector's pod by itself: the log names the new
  `lastRecovery` of the profile's status and the self test must pass again.
- `HSM_REBOOT=1`: the VM is then powered off and on. Once the appliance is ready again the profile must be available
  and the self test pass without the profile being saved again.

```bash
USB_HOST=vendorid=0x1050,productid=0x0030 HSM=yubihsm HSM_REPLUG=1 HSM_REBOOT=1 make boot-test MEDIA=iso ARCH=arm64
```

On Linux, QEMU needs write access to the device's node in `/dev/bus/usb`.

By default `test/boot/drive` answers the wizard through the API. With `E2E=1` the Playwright tests in `test/e2e` answer
it in Chromium instead and then change settings in the console (DNS servers, a trusted CA, a component, the audit log):

```bash
(cd test/e2e && npm ci && npx playwright install --with-deps chromium)
E2E=1 make boot-test MEDIA=iso ARCH=amd64
```

On macOS, `npx playwright install chromium` is enough: `--with-deps` installs the system libraries Chromium needs on
Linux.

The tests in `test/e2e/fake` need no appliance: they run the console from the Vite dev server against a fake API (run
`npm ci` in `web` first):

```bash
(cd test/e2e && npx playwright test -c fake/playwright.config.ts)
```

Hosts: macOS on Apple silicon for arm64 (QEMU from Homebrew, HVF), Linux with KVM for the host's architecture
(`qemu-system-x86` and `ovmf` for amd64, `qemu-system-arm` and `qemu-efi-aarch64` for arm64). The VM forwards
`127.0.0.1:18443` to the console, `127.0.0.1:18444` to the status endpoint, `127.0.0.1:10443` to the UI and
`127.0.0.1:15000` to the Talos API. To run a VM by hand, use `test/boot/vm.sh start|stop|status`.

## CI

`.github/workflows/ci.yaml` runs on every pull request and every push to `main`, with a read-only token: the Go
tests with coverage, the check that generated files are committed, golangci-lint, the console's lint, tests, build and
licence checks, the type check and licence check of the browser test in `test/e2e`, and a server-side dry run of the
add-on manifests on a kind cluster. When the run succeeds, `.github/workflows/sonar.yaml` analyses the commit with the
coverage reports of the run.

`.github/workflows/build.yaml` builds the images on every pull request and every push to `main`, for amd64
(`ubuntu-latest`) and arm64 (`ubuntu-24.04-arm`), and boot-tests the amd64 ISO with KVM and `E2E=1`; for that it
installs only the locked `test/e2e` dependencies and Chromium. The arm64 runner has no KVM, so arm64 is boot-tested
locally on macOS. The build itself is the reusable workflow `.github/workflows/images.yaml`, called by two jobs:
`pr` runs with a read-only token against a `registry:3` container inside the job and never logs in to GHCR, and
`publish` (pushes to `main` and manual runs on `main`) has `packages: write`, pushes the intermediate images to
`ghcr.io/omnitrustilm/appliance-ng` and keeps the ISO, qcow2 and `SHA256SUMS` as artifacts for three days. The build
needs at least 40 GB of free disk after the runner clean-up and fails with a clear message otherwise.

## Releases

Tags are `X.Y.Z`, without a `v`. The maintainer sets `version` in `release.yaml`, labels the merged pull requests
and cuts the tag by hand from `main`. GitHub generates the release notes from the labels with `.github/release.yml`
(synced from the organization); a committed `release-notes/X.Y.Z.md` replaces them. The bundles carry the same notes.
The tag runs `.github/workflows/release.yaml`. It publishes the images, runs the long tests it can and, once they
pass, pushes the system and platform bundles of each architecture to `ghcr.io/omnitrustilm/appliance-ng/{system,platform}:X.Y.Z-<arch>`, signs them, attaches an SPDX SBOM
of each as an attestation and creates a draft GitHub release with the notes, the SBOMs and `cosign.pub`. The maintainer
publishes the draft. The system bundle carries the installer and manager images the run built. Signatures
are made with the key behind `cosign.pub` and are not written to a public transparency log. A manual run with
`dry-run` pushes the bundles under `ghcr.io/omnitrustilm/appliance-ng/dev/` as `<commit>-<arch>`, signs them with a
throw-away key pair made in the run, keeps its public key as the `dry-run-cosign-pub-<arch>` artifact and drafts no
release.

The long VM tests (`restore`, `bundle-load`, `platform-update`, `system-update`) are in
`.github/workflows/long-tests.yaml`. They run on pull requests labelled `long-tests` and on manual dispatch. The tag
run does not run `bundle-load`, `platform-update` or `system-update`, because they need a test signing key: run them
through the label before tagging.

`make bundles ARCH=amd64` builds the unsigned bundles into `out/<arch>/bundles/`; with `PUSH=1 REGISTRY=<registry>`
it also pushes them with oras.

`.github/workflows/platform-pin.yaml` runs daily and on demand. When the ILM operator has a newer release, it pins
that release, its ILM version and the platform image digests from its bill of materials, and opens a pull request.
`pin` reads the bill of materials from the operator module, so by hand the module moves first:

```bash
go get github.com/OmniTrustILM/operator@v<version> && go mod tidy
go run ./cmd/release pin --operator <version> [--ilm <version>]
```

Connector catalogue changes stay manual. The pull request is opened with the workflow token, which starts no CI:
close and reopen it to run the checks.

### VM images

Releases carry no ISO or qcow2. Check out the release tag and build them as described in Build:

```bash
git checkout X.Y.Z
make images ARCH=amd64
```

### Offline update file

On a machine with internet access and oras 1.4.0 or newer, this writes a bundle with its signature and SBOM into one
file for an appliance without internet access:

```bash
oras copy -r ghcr.io/omnitrustilm/appliance-ng/system:X.Y.Z-amd64 --to-oci-layout system-X.Y.Z-amd64:X.Y.Z-amd64 \
  && tar -C system-X.Y.Z-amd64 -cf system-X.Y.Z-amd64.tar oci-layout index.json blobs
```

The platform bundle is the same with `platform` in place of `system`.

### Verifying a bundle

The signatures are in no transparency log, so cosign checks them against `cosign.pub` alone:

```bash
cosign verify --key cosign.pub --insecure-ignore-tlog=true ghcr.io/omnitrustilm/appliance-ng/system:X.Y.Z-amd64
cosign verify-attestation --key cosign.pub --insecure-ignore-tlog=true --type spdxjson \
  ghcr.io/omnitrustilm/appliance-ng/system:X.Y.Z-amd64
```

An offline file verifies without network access, with the key the Appliance Manager embeds:

```bash
go run ./cmd/bundle verify --arch amd64 system-X.Y.Z-amd64.tar
```

## License

Licensed under the Apache License 2.0. See [LICENSE](LICENSE). The OmniTrust and ILM logos in the console are not
covered by that licence; see [web/src/assets/brand/TRADEMARKS.md](web/src/assets/brand/TRADEMARKS.md).
