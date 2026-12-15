// Command drive runs the onboarding wizard of the appliance through its API for the boot test.
//
//	drive part1 --url <console> --code <code> --user <user> --password <password> --seed-file <file>
//	            --host-name <fqdn> --ca-file <pem> [--server-name <ip>] [--gateway <ip>] [--dns <ip>[,<ip>...]]
//	drive part2 --url <console> --user <user> --password <password> --seed-file <file>
//	            --host-name <fqdn> [--component <name>] [--ca-file <pem>] [--server-name <ip>]
//	drive check --url <console> --user <user> --password <password> --seed-file <file>
//	            --host-name <fqdn> [--connector <display name> --ui-url <url> --ui-addr <host:port>]
//	drive kit --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --out <file> --passphrase-file <file> [--kube-addr <host:port>] [--apid <host:port>]
//	drive access --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            [--kube-addr <host:port>] [--apid <host:port>]
//	drive serve-targets --sftp <addr> --s3 <addr> --dir <dir> --guest-host <host> --sftp-password-file <file>
//	            --s3-secret-file <file>
//	drive backup --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --kit <file> --passphrase-file <file> --dir <dir> --guest-host <host> --sftp-fingerprint <fingerprint>
//	            --sftp-password-file <file> --s3-secret-file <file> [--sftp <addr>] [--s3 <addr>]
//	drive api METHOD PATH --url <console> --user <user> --password <password> --seed-file <file>
//	            --host-name <fqdn> [--body <json>]
//	drive restore --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --backup <file> --kit <file> --passphrase-file <file> --ilm-host <fqdn> --out <file>
//	            [--kube-addr <host:port>] [--apid <host:port>] [--ca-file <pem>] [--server-name <ip>]
//	drive ilm-marker --create|--check|--present --url <console> --host-name <fqdn> --credential <p12>
//	            --credential-password-file <file> --ui-url <url> --ui-addr <host:port>
//	            [--kit <file> --passphrase-file <file> --kube-addr <host:port> --client-secret-out <file>] [--direct]
//	drive cbom --create|--check --url <console> --user <user> --password <password> --seed-file <file>
//	            --host-name <fqdn> --credential <p12> --credential-password-file <file> --ui-url <url>
//	            --ui-addr <host:port>
//	drive bundle-load --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --file <bundle tar> --image <ref> --kit <file> --passphrase-file <file> [--kube-addr <host:port>]
//	drive credential --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --credential <p12> --credential-password-file <file>
//	drive update --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --file <bundle tar> [--kind system --talos-version <v> --kubernetes-version <v>]
//	drive rollback --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --kit <file> --passphrase-file <file> --ilm-version <x.y.z>
//	drive reboot --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --kit <file> --passphrase-file <file> --manager-image <ref> [--kube-addr <host:port>] [--apid <host:port>]
//	drive cluster address|add|wait|primary|replace|remove|reboot|proxy --url <console> --user <user> --password <password> --seed-file <file>
//	            --host-name <fqdn> [--virtual <ip> --console <ip>] [--node <setup address> --code-file <file> --join-host <fqdn>]...
//	            [--nodes <count>] [--to <fqdn>] [--out <file>] [--kit <file> --passphrase-file <file>]
//	            [--kube-addr <host:port>] [--kube-server-name <name>] [--name <fqdn>] [--via <host:port>]...
//	drive kubeconfig --kit <file> --passphrase-file <file> --out <file>
//	drive diag --url <console> --user <user> --password-file <file> --seed-file <file> --host-name <fqdn>
//	            --out <file> --dir <dir> [--kube-addr <host:port>]
//	drive support --url <console> --user <user> --password-file <file> --seed-file <file> --host-name <fqdn>
//	            --kit <file> --passphrase-file <file> --dir <dir> [--code-file <file>] [--kube-addr <host:port>]
//	            [--pin-file <file>] [--vendor-file <file>...]
//	drive hsm --url <console> --user <user> --password <password> --seed-file <file> --host-name <fqdn>
//	            --vendor softhsm|yubihsm|utimaco --pin-file <file> [--name <node fqdn>] [--present] [--replug]
//	            [--image <ref> --vendor-file <file>... [--registry-user <user> --registry-password-file <file>]]
//	drive probe start|stop|report --dir <dir> [--url <console> --host-name <fqdn> --credential <p12>
//	            --credential-password-file <file> --ui-url <url> --ui-addr <host:port>] [--event <unix seconds>]
//	            [--baseline-from <unix seconds>] [--nodes-log <file>]
//	drive serve-logs --syslog <addr> --otlp <addr> --dir <dir> --guest-host <host> --token-file <file>
//	drive logship add|outage|recover|remove --url <console> --user <user> --password <password> --seed-file <file>
//	            --host-name <fqdn> --dir <dir> --guest-host <host> --token-file <file> --kit <file>
//	            --passphrase-file <file> [--syslog <addr>] [--otlp <addr>] [--kube-addr <host:port>]
//
// Wherever a command takes --password or --code, --password-file and --code-file give the secret by a file instead, which
// keeps it off the process list; a secret is given by one of the two.
//
// part1 answers wizard part 1 of the first-boot service: the setup code, the administrator, the TOTP enrolment
// (the seed goes to --seed-file, mode 0600) and the node, with the address DHCP delivered as a static one and the
// gateway and DNS servers of the flags or else of DHCP, then applies; --mode restore sets the appliance up to restore
// a backup instead of running wizard part 2. part2 signs in to the Appliance Manager and answers wizard part 2 with
// the host name and the component, if any.
// check signs in and checks that the setup is complete, the manager applied its ILM settings through its own ILM
// identity, the built-in certificate is served and the audit log holds the sign-in and the wizard. With --connector
// it downloads the ILM administrator's credential and checks, through the ILM Core API at --ui-url reached at
// --ui-addr, that the connector registered. With --credential it keeps the credential there, mode 0600, encrypted
// with the password in --credential-password-file.
// kit signs in and issues the recovery kit, unless one is issued already (a browser test did), and confirms it. The
// kit goes to --out, mode 0600. It opens the kit with the passphrase in --passphrase-file, checks that its backup key
// is the appliance's, that its kubeconfig and talosconfig reach the cluster and the node at --kube-addr and --apid,
// and that no manager log holds the passphrase or a backup key.
// access signs in, issues a one-hour view kubeconfig and an os:reader talosconfig, checks that each works and
// revokes the kubeconfig. Neither prints a token, a key, a passphrase or a file's content.
// serve-targets runs an SFTP and an S3 server on the host until it is stopped, for the appliance to back up to; both
// keep their files under --dir. Their passwords are read from the given files or generated into them, mode 0600, and
// never printed; drive prints where they listen and the SFTP host key's fingerprint. S3 is served over HTTPS with a
// certificate for --guest-host from a CA generated at start, whose certificate goes to s3-ca.pem in --dir.
// backup signs in, scans the SFTP host key and checks it against --sftp-fingerprint, saves an SFTP and an S3 target
// at --guest-host and the ports of --sftp and --s3, the S3 one trusting the CA in --dir, tests both, backs up now and
// waits until both hold exactly the new backup under --dir. It downloads the backup and opens it with the key of the
// kit in --kit: the database must be included and managed, and the host name in appliance.yaml the one of
// --host-name. It prints names, sizes and counts, never a secret or a dump's content.
// api signs in to the Appliance Manager like part2, sends one request with the JSON body, if any, and prints its
// method and path only, never the answer.
// restore signs in to an appliance set up to restore, uploads the backup in --backup, checks it with the kit in --kit
// and starts a restore that sets the ILM host name --ilm-host, resuming it with the kit when it waits for it. Once it
// is done it checks that the status records the restore test, issues the kit again from --kit with the same
// passphrase into --out, mode 0600, confirms it and checks it like kit does. With --in-place it signs in to a set-up
// appliance instead, checks the appliance's local copy of the backup named like --backup with the kit and restores it
// in place, resuming it with the kit when it waits for it, until it is done.
// ilm-marker reaches the ILM at --ui-url through --ui-addr with the administrator credential in --credential, which
// the console's built-in CA must accept. --create creates the ILM group restore-marker. --check waits until the group
// is there, reads the ILM client's secret with the kubeconfig of the kit in --kit, checks that the Keycloak token
// endpoint of the ILM accepts it and refuses another one, and that no manager log holds it or the credential's
// password; with --client-secret-out it keeps the secret there, mode 0600, for the boot test's leak check. --present
// waits until the group is there. With --direct it reaches ILM Core straight through a port-forward with the
// kubeconfig of the kit in --kit instead of through the ILM edge, sending the credential's certificate as URL-encoded
// PEM in the client certificate header, as ILM 2.19.0 takes it: its Core refuses the header the edge sends.
// cbom signs in and reaches the ILM like ilm-marker. --create turns the CBOM repository on with its store on the
// appliance, waits until the CBOMRepositoryApplied and ILMSettingsApplied conditions are True and uploads a CBOM
// through ILM. --check waits for both conditions and checks that ILM lists that CBOM and reads its content from the
// repository.
// bundle-load loads the platform bundle in --file, runs a pod from --image, the bundle's curl image by digest as a load
// creates no tag, with the kubeconfig of the kit in --kit, and checks that a damaged copy of the file is refused. It
// prints sizes, states and reasons only.
// credential signs in and keeps the ILM administrator's credential in --credential, mode 0600, encrypted with the
// password in --credential-password-file, without checking ILM.
// update signs in, loads the platform bundle in --file, installs it and waits until the update is done and the
// appliance runs the bundle's ILM version. rollback signs in, rolls the last platform update back with the kit in
// --kit, resuming it with the kit when it waits for it, and waits until it is done and the appliance runs ILM
// --ilm-version. Both print versions, steps and reasons only. update --kind system loads the system bundle in --file
// instead, installs it, which replaces the manager and reboots the node, and waits until it is done and the appliance
// runs the bundle's version, Talos --talos-version and Kubernetes --kubernetes-version.
// reboot signs in and power-cycles the node with the talosconfig of the kit in --kit, waits with the kit's kubeconfig
// until the node is Ready with another boot ID, zot is available and the manager DaemonSet runs --manager-image, and
// checks that the last update is a system update that is done without a failure. It prints boot IDs, images and steps
// only.
// cluster signs in. address sets the virtual cluster address --virtual with the console address --console and waits
// until the change is done. add probes each --node with the setup code in its --code-file, adds them all in one call
// under their --join-host names, each keeping its DHCP address as a static one, and waits until every one joined. wait
// waits until the cluster has --nodes nodes, all ready, caught up and read, and is healthy; with --kit, until every
// quorum queue has a member on each of three voting nodes, or its one member below three; classic queues, which ILM
// 2.20.0 and older declare, are skipped; with --out it writes the leader's host name there. primary switches the
// PostgreSQL primary over to the node --to, or else the one that holds the console address, with the kit's
// kubeconfig, and writes its host name and the roles it holds to --out. replace, remove and reboot run that action on
// the node --name, retrying while the node still counts as up, and wait until it is done. proxy runs a web server pod on the node --name and fetches its page through the
// API server at each --via with the kit's kubeconfig, then deletes it. They print host names, steps, fingerprints and
// counts, never a setup code.
// probe start probes once a second, until probe stop, ILM's health and a new ILM group through the ILM at --ui-url
// reached at --ui-addr with the administrator credential, and the console's /healthz at --url, logging each answer to
// probe.log in --dir. probe report prints the longest failing run before --baseline-from as planned work, each
// target's failures from --baseline-from to --event and, after it, its longest failing run, failing seconds, time to
// the first success and time until it is back for good, and the acknowledged writes ILM does not list. It fails
// outside the planned-work bar (plannedBars in probe.go) or the hard-loss bar (probeBars), when an acknowledged write
// is lost, and when more than baselineFailureLimit of a target's baseline requests failed. With --nodes-log, the output
// of drive update --kind system on a cluster, it also judges against nodeBars each node's window, from the previous
// node's done or the update's start to its own done, and the console over the whole update.
// kubeconfig writes the kubeconfig of the kit in --kit to --out, mode 0600, for kubectl to gather the state of a
// failed step; it does not sign in.
// diag signs in, issues a one-hour view kubeconfig into --out, mode 0600, and saves into --dir the TLSOption ilm-mtls,
// the administrator Certificates and the logs of Traefik, cert-manager and the ILM operator, for a failed connector
// registration. It reads no Secret and prints no file's content.
// support signs in, collects a support bundle and an audit export into --dir and checks them (see checkSupport): neither
// may hold a secret drive knows, the setup code in --code-file and the ILM administrator's password read with the kit
// in --kit among them, and the HSM PIN in --pin-file and the vendor files of --vendor-file when given. A file that
// holds one is not kept, and drive names the secret and the file, never the value.
// hsm signs in and replaces the HSM profiles with the profile boot-<vendor> and the PIN in --pin-file: a softhsm
// network profile, a yubihsm usb profile on the node --name, or a utimaco network profile on the vendor sidecar
// image --image with the vendor files --vendor-file. For utimaco it first adds the registry of --image with the user
// --registry-user and the password in --registry-password-file, and runs the pre-flight of the profile, which must
// pass. With --present it saves nothing and uses the profile that is there. It waits until the profile is available
// with its token UP and runs its self test, which generates a key pair on the token and signs with it. With --replug
// it then asks the person at the host to unplug the YubiHSM and plug it in again, waits until the manager recreated
// the connector's pod by itself and the profile is available again, and runs the self test again. No answer of the
// HSM API, the audit log or the status may hold the PIN or the content of a vendor file.
// serve-logs runs a syslog receiver (RFC 5424, octet-counted, over TLS) and an OTLP/HTTP receiver (HTTPS, gzip, the
// bearer token in --token-file, generated when missing) until it is stopped. Their certificate for --guest-host comes
// from a CA kept in --dir, made on the first start, so a restarted receiver is still trusted. They append each syslog
// frame to syslog.log and each OTLP record to otlp.jsonl in --dir.
// logship signs in. add saves the destinations siem (syslog, everything) and otel (OTLP/HTTP, audit only, the bearer
// token) at --guest-host and the ports of --syslog and --otlp, both trusting the receivers' CA, sends a test record
// to each and waits until syslog holds its test record, a container's, a Talos and an audit record, OTLP its test
// record and the audit record and nothing but audit records, and both are delivering. outage, with the receivers
// stopped, turns debug logging of the manager on and off and waits until both destinations fail or buffer; recover,
// with the receivers back, waits until those audit entries arrive at both. remove deletes both destinations and
// waits until the collector is gone. No answer, the audit export, the manager's logs or the collector's ConfigMap may
// hold the token.
//
// Every connection is verified. part1 trusts the self-signed certificate of the first-boot service given with
// --ca-file for --server-name, the node address it is issued for. part2 and restore trust that certificate too while
// the console still serves it, until setup is complete; restore then waits for the built-in certificate. part2 and
// restore without --ca-file, and check, wait until the console serves a certificate of the built-in CA for
// --host-name and then trust only the root CA of the built-in CA. drive prints
// step names and the outcome only, never the code, the password, the seed or a TOTP code: the boot test log is
// public.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"software.sslmate.com/src/go-pkcs12"
)

// Commands and setup modes named more than once.
const (
	cmdPart1    = "part1"
	cmdBackup   = "backup"
	cmdRestore  = "restore"
	modeNew     = "new"
	modeRestore = "restore"
)

// pollInterval is how often a wait asks again.
var pollInterval = 5 * time.Second

const (
	totpPeriod     = 30
	signInAttempts = 6
	waitTimeout    = 3 * time.Minute
	// registerTimeout bounds the wait for the connector to start and register with Core after the setup.
	registerTimeout = 15 * time.Minute
	// certificateTimeout bounds the wait for the built-in CA to issue the console's certificate after hand-over.
	certificateTimeout = 15 * time.Minute
)

// slirpNodeAddress is the address QEMU's user network gives the node, which the certificate of the first-boot
// service is issued for.
const slirpNodeAddress = "10.0.2.15" // NOSONAR: fixed by QEMU's user network, used only by the boot test

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	var o options
	fs.StringVar(&o.url, "url", "https://127.0.0.1:18443", "console URL")
	fs.StringVar(&o.code, "code", "", "setup code (part1)")
	fs.StringVar(&o.user, "user", "", "administrator user name")
	fs.StringVar(&o.password, "password", "", "administrator password")
	fs.StringVar(&o.passwordFile, "password-file", "", "file holding the administrator password, instead of --password")
	fs.StringVar(&o.seedFile, "seed-file", "", "file holding the TOTP seed")
	fs.StringVar(&o.hostName, "host-name", "", "host name of the appliance (part1, part2)")
	fs.StringVar(&o.firstNode, "first-node", "", "host name of the first node a backup names (backup; default --host-name)")
	fs.StringVar(&o.gateway, "gateway", "", "default gateway of the static address (part1; default from DHCP)")
	fs.StringVar(&o.dns, "dns", "", "comma-separated DNS servers (part1; default from DHCP)")
	fs.StringVar(&o.component, "component", "", "component to install (part2)")
	fs.StringVar(&o.connector, "connector", "", "display name of a connector that must register with Core (check)")
	fs.StringVar(&o.uiURL, "ui-url", "", "base URL of the ILM (check)")
	fs.StringVar(&o.uiAddr, "ui-addr", "", "address to reach the ILM at, host:port (check)")
	fs.StringVar(&o.caFile, "ca-file", "", "PEM certificate of the first-boot service to trust (part1, part2, restore)")
	fs.StringVar(&o.serverName, "server-name", slirpNodeAddress,
		"node address the certificate of the first-boot service is issued for (part1)")
	fs.StringVar(&o.body, "body", "", "JSON body of the request (api)")
	fs.StringVar(&o.out, "out", "", "file the recovery kit is written to, or read from when it is issued (kit)")
	fs.StringVar(&o.passphraseFile, "passphrase-file", "", "file holding the recovery kit passphrase (kit)")
	fs.StringVar(&o.kubeAddr, "kube-addr", "127.0.0.1:16443", "address to reach the cluster's API server at (kit, access, support)")
	fs.StringVar(&o.kubeServerName, "kube-server-name", "", "name the API server's certificate is verified for, instead of the kubeconfig's server")
	fs.StringVar(&o.apid, "apid", "127.0.0.1:15000", "address to reach the node's Talos API at (kit, access)")
	fs.StringVar(&o.kitFile, "kit", "", "file holding the recovery kit (backup, support)")
	fs.StringVar(&o.dir, "dir", "", "directory the SFTP and S3 servers keep their files in (serve-targets, backup); the bundle and the export go to it (support)")
	fs.StringVar(&o.sftpListen, "sftp", "127.0.0.1:2222", "address the SFTP server listens at (serve-targets)")
	fs.StringVar(&o.s3Listen, "s3", "127.0.0.1:9000", "address the S3 server listens at (serve-targets)")
	fs.StringVar(&o.sftpPasswordFile, "sftp-password-file", "", "file holding the SFTP password, generated when missing (serve-targets, backup)")
	fs.StringVar(&o.s3SecretFile, "s3-secret-file", "", "file holding the S3 secret key, generated when missing (serve-targets, backup)")
	fs.StringVar(&o.sftpFingerprint, "sftp-fingerprint", "", "host key fingerprint serve-targets printed (backup)")
	fs.StringVar(&o.guestHost, "guest-host", "", "address the appliance reaches the servers' ports at (serve-targets, backup)")
	fs.StringVar(&o.mode, "mode", modeNew, "new or restore (part1)")
	fs.StringVar(&o.backupFile, cmdBackup, "", "backup file to restore (restore)")
	fs.StringVar(&o.ilmHost, "ilm-host", "", "ILM host name the restore sets (restore)")
	fs.StringVar(&o.credential, "credential", "", "PKCS#12 file of the ILM administrator (check, ilm-marker)")
	fs.StringVar(&o.credentialPasswordFile, "credential-password-file", "", "file holding the password of --credential (check, ilm-marker)")
	fs.StringVar(&o.clientSecretOut, "client-secret-out", "", "file the ILM client's secret is written to (ilm-marker --check)")
	fs.StringVar(&o.bundleFile, "file", "", "platform bundle file to load (bundle-load)")
	fs.StringVar(&o.image, "image", "", "curl image by digest, which only the appliance's registry serves after the load (bundle-load); vendor sidecar image by digest (hsm)")
	fs.BoolVar(&o.create, "create", false, "create the marker group (ilm-marker)")
	fs.BoolVar(&o.check, "check", false, "check the marker group and Keycloak after a restore (ilm-marker)")
	fs.BoolVar(&o.present, "present", false, "wait until the marker group is there (ilm-marker); use the saved profile (hsm)")
	fs.BoolVar(&o.inPlace, "in-place", false, "restore the appliance's local copy of --backup onto itself (restore)")
	fs.BoolVar(&o.direct, "direct", false, "reach ILM Core through a port-forward with the kit's kubeconfig (ilm-marker)")
	fs.StringVar(&o.ilmVersion, "ilm-version", "", "ILM version the platform runs once rolled back (rollback)")
	fs.StringVar(&o.kind, "kind", kindPlatform, "kind of the bundle in --file, platform or system (update)")
	fs.StringVar(&o.talosVersion, "talos-version", "", "Talos version the node runs once the system update is done (update --kind system)")
	fs.StringVar(&o.kubernetesVersion, "kubernetes-version", "", "Kubernetes version the node runs once the system update is done (update --kind system)")
	fs.StringVar(&o.managerImage, "manager-image", "", "image the manager DaemonSet runs after the reboot (reboot)")
	fs.StringVar(&o.virtual, "virtual", "", "virtual cluster address (cluster address)")
	fs.StringVar(&o.console, "console", "", "virtual address of the console (cluster address)")
	fs.Func("node", "setup address of a node to add, repeated (cluster add)", appendTo(&o.nodes))
	fs.Func("code-file", "file holding the setup code of the --node at the same position (cluster add)", appendTo(&o.codeFiles))
	fs.Func("join-host", "host name of the --node at the same position (cluster add)", appendTo(&o.joinHosts))
	fs.IntVar(&o.nodeCount, "nodes", 0, "number of nodes the cluster has (cluster wait)")
	fs.StringVar(&o.to, "to", "", "host name of the node the database primary switches to (cluster primary)")
	fs.StringVar(&o.name, "name", "", "host name of the node to act on or reach (cluster replace, remove, reboot, proxy, encryption, secureboot; hsm --vendor yubihsm)")
	fs.StringVar(&o.encryption, "encryption", "", "tpm, node-key or none, how the node --name protects its volumes (cluster encryption)")
	fs.Func("via", "address of a node's API server, repeated (cluster proxy)", appendTo(&o.vias))
	fs.StringVar(&o.vendor, "vendor", "", "softhsm, yubihsm or utimaco, the vendor of the HSM profile (hsm)")
	fs.Func("vendor-file", "vendor file of the HSM profile, under its base name, repeated (hsm, support)", appendTo(&o.vendorFiles))
	fs.StringVar(&o.registryUser, "registry-user", "", "user name of the registry of --image (hsm)")
	fs.StringVar(&o.registryPasswordFile, "registry-password-file", "", "file holding the password of --registry-user (hsm)")
	fs.StringVar(&o.pinFile, "pin-file", "", "file holding the PIN of the HSM profile (hsm, support)")
	fs.BoolVar(&o.replug, "replug", false, "check the recovery after the YubiHSM is unplugged and plugged in again (hsm)")
	fs.Int64Var(&o.event, "event", 0, "unix second of the event the outages are measured from (probe report)")
	fs.Int64Var(&o.baselineFrom, "baseline-from", 0, "unix second the baseline starts at; earlier requests are planned work (probe report)")
	fs.StringVar(&o.nodesLog, "nodes-log", "", "output of drive update --kind system whose node steps are judged per node (probe report)")
	fs.StringVar(&o.syslogListen, "syslog", "127.0.0.1:6514", "address the syslog receiver listens at (serve-logs, logship)")
	fs.StringVar(&o.otlpListen, "otlp", "127.0.0.1:4318", "address the OTLP/HTTP receiver listens at (serve-logs, logship)")
	fs.StringVar(&o.tokenFile, "token-file", "", "file holding the OTLP bearer token, generated when missing (serve-logs, logship)")
	args := os.Args[2:]
	switch cmd {
	case "api":
		if len(args) < 2 {
			usage()
		}
		o.method, o.path, args = args[0], args[1], args[2:]
	case cmdCluster, cmdProbe, cmdLogship:
		if len(args) < 1 {
			usage()
		}
		o.action, args = args[0], args[1:]
	}
	_ = fs.Parse(args)

	run, ok := map[string]func(context.Context, options) error{
		cmdPart1: part1, "part2": part2, "check": check, "api": apiCall, "kit": kit, "access": access,
		cmdBackup: backupNow, "serve-targets": serveTargets, cmdRestore: restoreBackup, "ilm-marker": ilmMarker,
		cmdCBOM: cbomCommand, cmdBundleLoad: bundleLoad, cmdCredential: credentialCommand, cmdUpdate: platformUpdate,
		cmdRollback: rollbackUpdate, cmdReboot: rebootNode, cmdCluster: clusterCommand, cmdProbe: probeCommand,
		cmdKubeconfig: kubeconfigCommand, cmdHSM: hsmCommand, cmdDiag: diag, cmdSupport: supportCommand,
		cmdServeLogs: serveLogs, cmdLogship: logshipCommand,
	}[cmd]
	if !ok {
		usage()
	}
	if err := o.loadSecrets(cmd); err != nil {
		fmt.Fprintf(os.Stderr, "drive %s: %v\n", cmd, err)
		os.Exit(2)
	}
	if err := o.validate(cmd); err != nil {
		fmt.Fprintf(os.Stderr, "drive %s: %v\n", cmd, err)
		os.Exit(2)
	}
	timeout := 30 * time.Minute
	switch cmd {
	case cmdRestore:
		timeout = certificateTimeout + restoreTimeout
	case cmdBundleLoad:
		timeout = 2*bundleLoadTimeout + podTimeout
	case cmdUpdate:
		timeout = bundleLoadTimeout + systemUpdateTimeout + 2*versionsTimeout
	case cmdRollback:
		timeout = updateTimeout + waitTimeout
	case cmdReboot:
		timeout = rebootTimeout + waitTimeout
	case cmdCluster:
		timeout = certificateTimeout + joinTimeout + clusterWaitTimeout
	case cmdProbe:
		timeout = 24 * time.Hour
	case cmdDiag:
		timeout = diagTimeout
	case cmdHSM:
		timeout = certificateTimeout + 2*registerTimeout + 2*replugTimeout
	case cmdServeLogs:
		timeout = 24 * time.Hour
	case cmdLogship:
		timeout = certificateTimeout + 3*logshipTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := run(ctx, o); err != nil {
		fmt.Printf("drive %s: FAIL %v\n", cmd, err)
		os.Exit(1)
	}
	fmt.Printf("drive %s: OK\n", cmd)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: drive part1|part2|check|kit|access|backup|restore|bundle-load|credential|update|rollback|reboot --url <console> [flags]")
	fmt.Fprintln(os.Stderr, "       drive ilm-marker --create|--check|--present --url <console> [flags]")
	fmt.Fprintln(os.Stderr, "       drive cbom --create|--check --url <console> [flags]")
	fmt.Fprintln(os.Stderr, "       drive serve-targets --sftp <addr> --s3 <addr> --dir <dir> --guest-host <host> [flags]")
	fmt.Fprintln(os.Stderr, "       drive api METHOD PATH --url <console> [--body <json>] [flags]")
	fmt.Fprintln(os.Stderr, "       drive cluster address|add|wait|primary|replace|remove|proxy|encryption|secureboot --url <console> [flags]")
	fmt.Fprintln(os.Stderr, "       drive kubeconfig --kit <file> --passphrase-file <file> --out <file>")
	fmt.Fprintln(os.Stderr, "       drive diag --url <console> --out <file> --dir <dir> [flags]")
	fmt.Fprintln(os.Stderr, "       drive support --url <console> --kit <file> --passphrase-file <file> --dir <dir> [flags]")
	fmt.Fprintln(os.Stderr, "       drive hsm --vendor softhsm|yubihsm|utimaco --pin-file <file> --url <console> [flags]")
	fmt.Fprintln(os.Stderr, "       drive probe start|stop|report --dir <dir> [flags]")
	fmt.Fprintln(os.Stderr, "       drive serve-logs --dir <dir> --guest-host <host> --token-file <file> [flags]")
	fmt.Fprintln(os.Stderr, "       drive logship add|outage|recover|remove --url <console> [flags]")
	os.Exit(2)
}

type options struct {
	url, code, user, password, seedFile, hostName, gateway, dns string
	// passwordFile names the file that holds the password, which keeps it off the process list.
	passwordFile string
	// firstNode is the host name of the cluster's first node a backup names; hostName when empty.
	firstNode                                               string
	component, connector, uiURL, uiAddr, caFile, serverName string
	method, path, body                                      string
	out, passphraseFile, kubeAddr, apid, kubeServerName     string
	kitFile, dir, sftpListen, s3Listen                      string
	sftpPasswordFile, s3SecretFile, sftpFingerprint         string
	guestHost, mode, backupFile, ilmHost                    string
	credential, credentialPasswordFile, clientSecretOut     string
	bundleFile, image, ilmVersion                           string
	kind, talosVersion, kubernetesVersion, managerImage     string
	nodesLog                                                string
	action, virtual, console, to, name                      string
	encryption                                              string
	vendor, pinFile, registryUser, registryPasswordFile     string
	syslogListen, otlpListen, tokenFile                     string
	nodes, codeFiles, joinHosts, vias, vendorFiles          []string
	nodeCount                                               int
	event, baselineFrom                                     int64
	create, check, present, direct, inPlace, replug         bool
}

// appendTo is a flag function that appends each value to list.
func appendTo(list *[]string) func(string) error {
	return func(v string) error {
		*list = append(*list, v)
		return nil
	}
}

// loadSecrets reads the administrator password from --password-file and, for part1, the setup code from --code-file.
// A secret is given by its flag or by its file, not by both.
func (o *options) loadSecrets(cmd string) error {
	files := []struct {
		name, file string
		value      *string
	}{{"password", o.passwordFile, &o.password}}
	if cmd == cmdPart1 && len(o.codeFiles) > 0 {
		files = append(files, struct {
			name, file string
			value      *string
		}{"code", o.codeFiles[0], &o.code})
	}
	for _, s := range files {
		if s.file == "" {
			continue
		}
		if *s.value != "" {
			return fmt.Errorf("--%s and --%s-file are exclusive", s.name, s.name)
		}
		v, err := readSecret(s.file)
		if err != nil {
			return fmt.Errorf("read --%s-file: %w", s.name, err)
		}
		*s.value = v
	}
	return nil
}

func (o options) validate(cmd string) error {
	if done, err := o.validateWithoutSignIn(cmd); done {
		return err
	}
	switch {
	case o.user == "" || o.password == "" || o.seedFile == "":
		return errors.New("--user, --password and --seed-file are required")
	case o.hostName == "":
		return errors.New("--host-name is required")
	case o.connector != "" && (o.uiURL == "" || o.uiAddr == ""):
		return errors.New("--connector needs --ui-url and --ui-addr")
	case o.credential != "" && o.credentialPasswordFile == "":
		return errors.New("--credential needs --credential-password-file")
	case o.body != "" && !json.Valid([]byte(o.body)):
		return errors.New("--body is not valid JSON")
	}
	return o.validateCommand(cmd)
}

// validateWithoutSignIn checks the flags of a command that does not sign in, and reports whether cmd is one.
func (o options) validateWithoutSignIn(cmd string) (bool, error) {
	switch cmd {
	case "serve-targets":
		if o.dir == "" || o.guestHost == "" || o.sftpPasswordFile == "" || o.s3SecretFile == "" {
			return true, errors.New("--dir, --guest-host, --sftp-password-file and --s3-secret-file are required")
		}
	case cmdServeLogs:
		if o.dir == "" || o.guestHost == "" || o.tokenFile == "" {
			return true, errors.New("--dir, --guest-host and --token-file are required")
		}
	case "ilm-marker":
		return true, o.validateMarker()
	case cmdProbe:
		return true, o.validateProbe()
	case cmdKubeconfig:
		if o.kitFile == "" || o.passphraseFile == "" || o.out == "" {
			return true, errors.New("--kit, --passphrase-file and --out are required")
		}
	default:
		return false, nil
	}
	return true, nil
}

// validateCommand checks the flags a command that signs in needs besides those of the sign-in.
func (o options) validateCommand(cmd string) error {
	switch {
	case cmd == cmdPart1 && (o.code == "" || o.caFile == ""):
		return errors.New("--code and --ca-file are required")
	case cmd == cmdPart1 && !slices.Contains([]string{"", modeNew, modeRestore}, o.mode):
		return errors.New("--mode is new or restore")
	case cmd == "kit" && (o.out == "" || o.passphraseFile == ""):
		return errors.New("--out and --passphrase-file are required")
	case cmd == cmdDiag && (o.out == "" || o.dir == ""):
		return errors.New("--out and --dir are required")
	case cmd == cmdSupport && (o.kitFile == "" || o.passphraseFile == "" || o.dir == ""):
		return errors.New("--kit, --passphrase-file and --dir are required")
	case cmd == cmdBackup && (o.kitFile == "" || o.passphraseFile == "" || o.dir == "" || o.guestHost == "" ||
		o.sftpFingerprint == "" || o.sftpPasswordFile == "" || o.s3SecretFile == ""):
		return errors.New("--kit, --passphrase-file, --dir, --guest-host, --sftp-fingerprint, --sftp-password-file and --s3-secret-file are required")
	case cmd == cmdRestore:
		return o.validateRestore()
	case cmd == cmdCluster:
		return o.validateCluster()
	case cmd == cmdLogship:
		return o.validateLogship()
	}
	return o.validateOperation(cmd)
}

// validateRestore checks the flags of a restore, in place or onto a new appliance.
func (o options) validateRestore() error {
	switch {
	case o.inPlace && (o.backupFile == "" || o.kitFile == "" || o.passphraseFile == ""):
		return errors.New("--backup, --kit and --passphrase-file are required")
	case !o.inPlace && (o.backupFile == "" || o.kitFile == "" || o.passphraseFile == "" || o.ilmHost == "" || o.out == ""):
		return errors.New("--backup, --kit, --passphrase-file, --ilm-host and --out are required")
	}
	return nil
}

// validateOperation checks the flags of the commands that drive a CBOM, a bundle, a credential, an update or a
// rollback.
func (o options) validateOperation(cmd string) error {
	switch {
	case cmd == cmdCBOM && (o.credential == "" || o.uiURL == "" || o.uiAddr == ""):
		return errors.New("--credential, --credential-password-file, --ui-url and --ui-addr are required")
	case cmd == cmdBundleLoad && (o.bundleFile == "" || o.image == "" || o.kitFile == "" || o.passphraseFile == ""):
		return errors.New("--file, --image, --kit and --passphrase-file are required")
	case cmd == cmdCredential && o.credential == "":
		return errNoCredential
	case cmd == cmdUpdate && o.bundleFile == "":
		return errors.New("--file is required")
	case cmd == cmdUpdate && !slices.Contains([]string{"", kindPlatform, kindSystem}, o.kind):
		return errors.New("--kind is platform or system")
	case cmd == cmdUpdate && o.kind == kindSystem && (o.talosVersion == "" || o.kubernetesVersion == ""):
		return errors.New("--kind system needs --talos-version and --kubernetes-version")
	case cmd == cmdReboot && (o.kitFile == "" || o.passphraseFile == "" || o.managerImage == ""):
		return errors.New("--kit, --passphrase-file and --manager-image are required")
	case cmd == cmdRollback && (o.kitFile == "" || o.passphraseFile == "" || o.ilmVersion == ""):
		return errors.New("--kit, --passphrase-file and --ilm-version are required")
	case cmd == cmdCBOM && o.create == o.check:
		return errors.New("one of --create and --check is required")
	case cmd == cmdHSM:
		return o.validateHSM()
	}
	return nil
}

// validateMarker checks the flags of ilm-marker, which does not sign in.
func (o options) validateMarker() error {
	switch {
	case o.hostName == "" || o.credential == "" || o.credentialPasswordFile == "" || o.uiURL == "" || o.uiAddr == "":
		return errors.New("--host-name, --credential, --credential-password-file, --ui-url and --ui-addr are required")
	case btoi(o.create)+btoi(o.check)+btoi(o.present) != 1:
		return errors.New("one of --create, --check and --present is required")
	case (o.check || o.direct) && (o.kitFile == "" || o.passphraseFile == ""):
		return errors.New("--check and --direct need --kit and --passphrase-file")
	case o.direct && o.check:
		return errors.New("--direct goes with --create or --present")
	}
	return nil
}

// validateCluster checks the flags of drive cluster's action besides those of the sign-in.
func (o options) validateCluster() error {
	switch {
	case !slices.Contains([]string{"address", "add", "wait", "primary", actionReplace, actionRemove, actionReboot, actionProxy,
		actionEncryption, actionSecureBoot}, o.action):
		return errors.New("the action is address, add, wait, primary, replace, remove, reboot, proxy, encryption or secureboot")
	case slices.Contains([]string{actionReplace, actionRemove, actionReboot, actionProxy, actionEncryption}, o.action) && o.name == "":
		return errors.New("--name is required")
	case o.action == actionEncryption && !slices.Contains([]string{"tpm", "node-key", "none"}, o.encryption):
		return errors.New("--encryption is tpm, node-key or none")
	case o.action == actionProxy && len(o.vias) == 0:
		return errors.New("--via is required")
	case o.action == "address" && (o.virtual == "" || o.console == ""):
		return errors.New("--virtual and --console are required")
	case o.action == "add" && (len(o.nodes) == 0 || len(o.codeFiles) != len(o.nodes) || len(o.joinHosts) != len(o.nodes)):
		return errors.New("each --node needs a --code-file and a --join-host")
	case o.action == "wait" && o.nodeCount < 1:
		return errors.New("--nodes is required")
	case (o.action == "primary" || o.action == actionProxy || o.kitFile != "") && (o.kitFile == "" || o.passphraseFile == ""):
		return errors.New("--kit and --passphrase-file are required")
	}
	return nil
}

// validateProbe checks the flags of drive probe's action.
func (o options) validateProbe() error {
	switch {
	case !slices.Contains([]string{"start", "stop", "report"}, o.action):
		return errors.New("the action is start, stop or report")
	case o.dir == "":
		return errors.New("--dir is required")
	case o.action == "stop":
		return nil
	case o.hostName == "" || o.credential == "" || o.credentialPasswordFile == "" || o.uiURL == "" || o.uiAddr == "":
		return errors.New("--host-name, --credential, --credential-password-file, --ui-url and --ui-addr are required")
	case o.action == "report" && o.event == 0:
		return errors.New("--event is required")
	}
	return nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func step(name string) { fmt.Printf("drive: %s\n", name) }

// part1 answers wizard part 1 and applies it.
func part1(ctx context.Context, o options) error {
	roots, err := loadRoots(o.caFile)
	if err != nil {
		return err
	}
	c := newClient(o.url, roots, o.serverName)
	step("waiting for wizard part 1")
	if err := waitFor(ctx, func() error { return c.call(ctx, http.MethodGet, "/appliance/api/v1/setup/state", nil, nil) }); err != nil {
		return err
	}
	step("setup code")
	var tok struct{ CsrfToken string }
	if err := c.call(ctx, http.MethodPost, "/appliance/api/v1/setup/code", map[string]string{"code": o.code}, &tok); err != nil {
		return err
	}
	c.csrf = tok.CsrfToken
	mode := cmp.Or(o.mode, modeNew)
	step(mode + " appliance")
	if err := c.call(ctx, http.MethodPut, "/appliance/api/v1/setup/mode", map[string]string{"mode": mode}, nil); err != nil {
		return err
	}
	step("administrator")
	admin := map[string]string{"user": o.user, "password": o.password}
	if err := c.call(ctx, http.MethodPut, "/appliance/api/v1/setup/admin", admin, nil); err != nil {
		return err
	}
	step("TOTP enrolment")
	var enrol struct{ Seed string }
	if err := c.call(ctx, http.MethodPost, "/appliance/api/v1/setup/totp", nil, &enrol); err != nil {
		return err
	}
	now := time.Now()
	code, err := totpCode(enrol.Seed, now)
	if err != nil {
		return err
	}
	step("TOTP confirmation")
	if err := c.call(ctx, http.MethodPost, "/appliance/api/v1/setup/totp/confirm", map[string]string{"code": code}, nil); err != nil {
		return err
	}
	if err := writeSeed(o.seedFile, enrol.Seed, now); err != nil {
		return err
	}
	step("node")
	node, err := c.nodeSettings(ctx, o)
	if err != nil {
		return err
	}
	if err := c.call(ctx, http.MethodPut, "/appliance/api/v1/setup/node", node, nil); err != nil {
		return err
	}
	step("apply")
	return c.call(ctx, http.MethodPost, "/appliance/api/v1/setup/apply", nil, nil)
}

// nodeSettings makes the address DHCP delivered static, with the gateway and DNS servers of o or else of DHCP, the
// Talos default time servers and no proxy.
func (c *client) nodeSettings(ctx context.Context, o options) (map[string]any, error) {
	var dhcp struct {
		Address, Gateway string
		DNS              []string `json:"dns"`
	}
	if err := c.call(ctx, http.MethodGet, "/appliance/api/v1/setup/dhcp", nil, &dhcp); err != nil {
		return nil, err
	}
	if o.gateway != "" {
		dhcp.Gateway = o.gateway
	}
	if o.dns != "" {
		dhcp.DNS = strings.Split(o.dns, ",")
	}
	if dhcp.Address == "" || dhcp.Gateway == "" || len(dhcp.DNS) == 0 {
		return nil, fmt.Errorf("no address (%q), gateway (%q) or DNS server (%q)", dhcp.Address, dhcp.Gateway, dhcp.DNS)
	}
	fmt.Printf("drive: static address %s gateway %s dns %s\n", dhcp.Address, dhcp.Gateway, strings.Join(dhcp.DNS, ","))
	return map[string]any{
		"hostName": o.hostName, "address": dhcp.Address, "gateway": dhcp.Gateway, "dns": dhcp.DNS, "ntp": []string{},
	}, nil
}

// part2 signs in to the Appliance Manager and answers wizard part 2.
func part2(ctx context.Context, o options) error {
	c, err := setupClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	step("wizard part 2")
	components := []string{}
	if o.component != "" {
		components = append(components, o.component)
	}
	platform := map[string]any{"hostName": o.hostName, "components": components}
	return c.call(ctx, http.MethodPut, "/appliance/api/v1/wizard/platform", platform, nil)
}

// check signs in and checks the outcome of the setup.
func check(ctx context.Context, o options) error {
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	step("status")
	var st struct {
		Setup      string
		Conditions []condition
	}
	if err := c.call(ctx, http.MethodGet, "/appliance/api/v1/status", nil, &st); err != nil {
		return err
	}
	fmt.Printf("drive: setup %s\n", st.Setup)
	for _, cond := range st.Conditions {
		fmt.Printf("drive: %s=%s\n", cond.Type, cond.Status)
	}
	if st.Setup != "complete" {
		return fmt.Errorf("setup is %q, want complete", st.Setup)
	}
	for _, want := range []string{"HandoverComplete", "AddonsReady", "PlatformReady", "CertificateReady"} {
		if !slices.ContainsFunc(st.Conditions, func(c condition) bool {
			return c.Type == want && c.Status == "True"
		}) {
			return fmt.Errorf("condition %s is not True", want)
		}
	}
	step("ILM settings")
	if err := waitUntil(ctx, registerTimeout, func() error { return c.conditionsTrue(ctx, conditionILMSettings) }); err != nil {
		return err
	}
	step("audit log")
	if err := c.checkAudit(ctx); err != nil {
		return err
	}
	step("console certificate")
	if err := waitFor(ctx, func() error { return c.servesBuiltinCertificate(ctx) }); err != nil {
		return err
	}
	if o.connector == "" {
		return nil
	}
	step("administrator credential")
	cert, err := c.keptCredential(ctx, o)
	if err != nil {
		return err
	}
	step("connector registration")
	ui, err := uiClient(ctx, c, o, cert)
	if err != nil {
		return err
	}
	history := newErrorHistory()
	err = waitUntil(ctx, registerTimeout, history.record(func() error {
		return connectorRegistered(ctx, ui, o.uiURL, o.connector)
	}))
	if err != nil {
		history.print()
	}
	return err
}

// apiCall signs in to the Appliance Manager and sends the request of o.
func apiCall(ctx context.Context, o options) error {
	c, err := managerClient(ctx, o)
	if err != nil {
		return err
	}
	if err := c.signIn(ctx, o); err != nil {
		return err
	}
	return c.send(ctx, o)
}

// send sends the request of o and prints its step name, never the answer, which may hold a secret.
func (c *client) send(ctx context.Context, o options) error {
	step(o.method + " " + o.path)
	var body any
	if o.body != "" {
		body = json.RawMessage(o.body)
	}
	return c.call(ctx, o.method, o.path, body, nil)
}

// keptCredential downloads the ILM administrator's credential, under the password in o.credentialPasswordFile or a
// random one, and keeps it in o.credential when that is set.
func (c *client) keptCredential(ctx context.Context, o options) (tls.Certificate, error) {
	password := rand.Text()
	if o.credentialPasswordFile != "" {
		var err error
		if password, err = readSecret(o.credentialPasswordFile); err != nil {
			return tls.Certificate{}, err
		}
	}
	cert, pfx, err := c.adminCredential(ctx, password)
	if err != nil || o.credential == "" {
		return cert, err
	}
	return cert, writeSecret(o.credential, pfx)
}

// adminCredential downloads the ILM administrator's certificate and key under password, waiting until the platform
// issued them, and returns them as a TLS client certificate and as the PKCS#12 file. The manager hands each
// certificate out once.
func (c *client) adminCredential(ctx context.Context, password string) (tls.Certificate, []byte, error) {
	var pfx []byte
	var final error
	err := waitFor(ctx, func() error {
		body := map[string]string{"password": password}
		err := c.call(ctx, http.MethodPost, "/appliance/api/v1/platform/admin-credential", body, &pfx)
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound {
			return err // not issued yet
		}
		final = err
		return nil
	})
	if err = errors.Join(err, final); err != nil {
		return tls.Certificate{}, nil, err
	}
	cert, err := credentialCertificate(pfx, password)
	return cert, pfx, err
}

// credentialCertificate decodes the administrator credential pfx with password into a TLS client certificate.
func credentialCertificate(pfx []byte, password string) (tls.Certificate, error) {
	key, leaf, chain, err := pkcs12.DecodeChain(pfx, password)
	if err != nil {
		return tls.Certificate{}, errors.New("the administrator credential does not decode")
	}
	cert := tls.Certificate{PrivateKey: key, Leaf: leaf, Certificate: [][]byte{leaf.Raw}}
	for _, ca := range chain {
		cert.Certificate = append(cert.Certificate, ca.Raw)
	}
	fmt.Printf("drive: administrator certificate %q serial %s issued by %q AKI %s not before %s\n", leaf.Subject.CommonName,
		leaf.SerialNumber, leaf.Issuer.String(), hex.EncodeToString(leaf.AuthorityKeyId), leaf.NotBefore.UTC().Format(time.RFC3339))
	return cert, nil
}

// uiClient reaches the ILM at o.uiAddr whatever the URL's host. It verifies the ILM edge certificate against the root
// CA of the built-in CA for the host name of o.uiURL, and presents cert when the server asks for one, printing the CAs
// the server accepts once for each distinct set.
func uiClient(ctx context.Context, c *client, o options, cert tls.Certificate) (*http.Client, error) {
	u, err := url.Parse(o.uiURL)
	if err != nil {
		return nil, fmt.Errorf("--ui-url: %w", err)
	}
	root, _, err := c.fetchRootCA(ctx)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	accepted := &acceptableCAs{known: []*x509.Certificate{root}}
	for _, der := range cert.Certificate[min(1, len(cert.Certificate)):] {
		if ca, err := x509.ParseCertificate(der); err == nil {
			accepted.known = append(accepted.known, ca)
		}
	}
	addr := o.uiAddr
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, addr)
			},
			TLSClientConfig: &tls.Config{
				RootCAs:    roots,
				ServerName: u.Hostname(),
				GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
					accepted.log(info.AcceptableCAs)
					return &cert, nil
				},
			},
		},
	}, nil
}

// connectorRegistered checks through the Core API at base that the connector with the display name is registered:
// connected, or waiting for approval.
func connectorRegistered(ctx context.Context, ui *http.Client, base, name string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+"/api/v1/connectors", nil)
	if err != nil {
		return err
	}
	res, err := ui.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GET /api/v1/connectors: HTTP %d", res.StatusCode)
	}
	var connectors []struct{ Name, Status string }
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&connectors); err != nil {
		return fmt.Errorf("GET /api/v1/connectors: decode the answer: %w", err)
	}
	i := slices.IndexFunc(connectors, func(c struct{ Name, Status string }) bool { return c.Name == name })
	if i < 0 {
		return fmt.Errorf("core lists no connector %q among %d", name, len(connectors))
	}
	status := connectors[i].Status
	if status != "connected" && status != "waitingForApproval" {
		return fmt.Errorf("connector %q has status %q", name, status)
	}
	fmt.Printf("drive: connector %q registered, status %s\n", name, status)
	return nil
}

// checkAudit checks that the audit log holds a successful sign-in and a successful wizard part 2.
func (c *client) checkAudit(ctx context.Context) error {
	var audit struct {
		Items []struct{ Action, Result string }
	}
	if err := c.call(ctx, http.MethodGet, "/appliance/api/v1/audit", nil, &audit); err != nil {
		return err
	}
	for _, action := range []string{"sign-in", "wizard-platform"} {
		if !slices.ContainsFunc(audit.Items, func(e struct{ Action, Result string }) bool {
			return e.Action == action && e.Result == "success"
		}) {
			return fmt.Errorf("audit log has no successful %s", action)
		}
	}
	fmt.Printf("drive: audit log holds %d entries\n", len(audit.Items))
	return nil
}

// fetchRootCA downloads the root CA of the built-in CA from the console and returns it with the TLS state of the
// connection.
func (c *client) fetchRootCA(ctx context.Context) (*x509.Certificate, *tls.ConnectionState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/appliance/api/v1/ca.pem", nil)
	if err != nil {
		return nil, nil, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.TLS == nil || len(res.TLS.PeerCertificates) == 0 {
		return nil, nil, errors.New("the console presented no certificate")
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("GET /appliance/api/v1/ca.pem: HTTP %d", res.StatusCode)
	}
	block, _ := pem.Decode(body)
	if block == nil {
		return nil, nil, errors.New("ca.pem holds no certificate")
	}
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return root, res.TLS, nil
}

// servesBuiltinCertificate checks that the console's certificate chains to the root CA of the built-in CA.
func (c *client) servesBuiltinCertificate(ctx context.Context) error {
	root, state, err := c.fetchRootCA(ctx)
	if err != nil {
		return err
	}
	peers := state.PeerCertificates
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	for _, cert := range peers[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := peers[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates}); err != nil {
		return fmt.Errorf("the console's certificate does not chain to the built-in CA: %w", err)
	}
	fmt.Printf("drive: console certificate issued by %q\n", peers[0].Issuer.CommonName)
	return nil
}

// setupClient returns a client of the console for wizard part 2 or a restore. Until setup is complete the console
// serves the setup certificate of the first-boot service, given with --ca-file for --server-name; without it, or once
// the console serves a certificate of the built-in CA, it is the client managerClient returns.
func setupClient(ctx context.Context, o options) (*client, error) {
	if o.caFile == "" {
		return managerClient(ctx, o)
	}
	roots, err := loadRoots(o.caFile)
	if err != nil {
		return nil, err
	}
	step("waiting for the setup or the built-in certificate")
	var c *client
	err = waitUntil(ctx, certificateTimeout, func() error {
		setup := newClient(o.url, roots, o.serverName)
		if _, _, setupErr := setup.fetchRootCA(ctx); setupErr == nil {
			c = setup
			return nil
		}
		builtin, builtinErr := trustBuiltinCA(ctx, o.url, o.hostName)
		c = builtin
		return builtinErr
	})
	return c, err
}

// managerClient waits until the console serves a certificate of the built-in CA for o.hostName and returns a
// client that verifies the console against the root CA of the built-in CA.
func managerClient(ctx context.Context, o options) (*client, error) {
	step("waiting for the built-in certificate")
	var c *client
	err := waitUntil(ctx, certificateTimeout, func() error {
		var err error
		c, err = trustBuiltinCA(ctx, o.url, o.hostName)
		return err
	})
	return c, err
}

// trustBuiltinCA returns a client of the console at base that trusts the root CA of the built-in CA for host. The
// root CA comes from the console itself, so it is trusted on first use: the certificate the console presents for
// host is pinned, the root CA is fetched over a connection verified against that pin and is accepted only when it
// issued the pinned certificate.
func trustBuiltinCA(ctx context.Context, base, host string) (*client, error) {
	presented, err := servedChain(ctx, base, host)
	if err != nil {
		return nil, err
	}
	pinned := x509.NewCertPool()
	pinned.AddCert(presented[0])
	root, _, err := newClient(base, pinned, host).fetchRootCA(ctx)
	if err != nil {
		return nil, err
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	for _, cert := range presented[1:] {
		intermediates.AddCert(cert)
	}
	opts := x509.VerifyOptions{DNSName: host, Roots: roots, Intermediates: intermediates}
	if _, err := presented[0].Verify(opts); err != nil {
		return nil, fmt.Errorf("the console's certificate does not chain to the built-in CA: %w", err)
	}
	return newClient(base, roots, host), nil
}

// servedChain returns the certificates the console at base presents for host. They are not verified against any
// root: the caller decides whether to trust them.
func servedChain(ctx context.Context, base, host string) ([]*x509.Certificate, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config:    &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
	}
	conn, err := dialer.DialContext(ctx, "tcp", u.Host)
	var unverified *tls.CertificateVerificationError
	switch {
	case errors.As(err, &unverified):
		// The handshake stops at the unknown issuer and hands over what the console presented.
		return unverified.UnverifiedCertificates, nil
	case err != nil:
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates, nil
}

// signIn signs in with the password and a TOTP code of a step not used before, which the manager would refuse as a
// replay. The seed file's modification time records the last step used. Failures are retried a few times, each
// with a fresh step, as the administrator may not be imported yet.
func (c *client) signIn(ctx context.Context, o options) error {
	step("waiting for the manager")
	if err := waitFor(ctx, func() error { return c.call(ctx, http.MethodGet, "/healthz", nil, nil) }); err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		step("sign-in")
		err := c.signInOnce(ctx, o)
		if err == nil {
			return nil
		}
		if attempt == signInAttempts {
			return err
		}
		fmt.Printf("drive: sign-in failed (%v), retrying\n", err)
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
			if err := sleep(ctx, time.Duration(apiErr.RetryAfter)*time.Second); err != nil {
				return err
			}
		}
	}
}

func (c *client) signInOnce(ctx context.Context, o options) error {
	seed, used, err := readSeed(o.seedFile)
	if err != nil {
		return err
	}
	if err := sleep(ctx, untilNextStep(used, time.Now())); err != nil {
		return err
	}
	now := time.Now()
	code, err := totpCode(seed, now)
	if err != nil {
		return err
	}
	if err := os.Chtimes(o.seedFile, now, now); err != nil {
		return err
	}
	var tok struct{ CsrfToken string }
	body := map[string]string{"user": o.user, "password": o.password, "totp": code}
	if err := c.call(ctx, http.MethodPost, "/appliance/api/v1/session", body, &tok); err != nil {
		return err
	}
	c.csrf = tok.CsrfToken
	return nil
}

// totpCode returns the TOTP code of seed at t as the appliance computes it: SHA-1, 6 digits, 30-second steps.
func totpCode(seed string, t time.Time) (string, error) {
	code, err := totp.GenerateCodeCustom(seed, t, totp.ValidateOpts{
		Period: totpPeriod, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	if err != nil {
		return "", errors.New("the TOTP seed is not valid base32")
	}
	return code, nil
}

// untilNextStep returns how long to wait at now until a TOTP step later than the one of used begins.
func untilNextStep(used, now time.Time) time.Duration {
	next := time.Unix((used.Unix()/totpPeriod+1)*totpPeriod, 0)
	return max(next.Sub(now), 0)
}

// writeSeed writes the seed to path, readable by the owner only, and records used as the last step used.
func writeSeed(path, seed string, used time.Time) error {
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return os.Chtimes(path, used, used)
}

func readSeed(path string) (seed string, used time.Time, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", time.Time{}, err
	}
	return strings.TrimSpace(string(data)), info.ModTime(), nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// waitFor calls f every pollInterval until it succeeds or waitTimeout passes, and returns its last error.
func waitFor(ctx context.Context, f func() error) error {
	return waitUntil(ctx, waitTimeout, f)
}

// waitUntil calls f every pollInterval until it succeeds, fails with errPINDisclosed, errFileDisclosed or
// errPasswordDisclosed, or timeout passes, and returns its last error.
func waitUntil(ctx context.Context, timeout time.Duration, f func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := f()
		if err == nil || disclosed(err) || time.Now().After(deadline) {
			return err
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
}

// disclosed tells whether err reports an answer that holds a secret, which a later answer cannot undo.
func disclosed(err error) bool {
	return errors.Is(err, errPINDisclosed) || errors.Is(err, errFileDisclosed) || errors.Is(err, errPasswordDisclosed)
}

type client struct {
	base string
	http *http.Client
	csrf string
}

// loadRoots returns a pool of the PEM certificates in the file at path.
func loadRoots(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("%s holds no PEM certificate", path)
	}
	return roots, nil
}

// newClient returns a client of the console at base that verifies the console's certificate against roots for
// serverName.
func newClient(base string, roots *x509.CertPool, serverName string) *client {
	jar, _ := cookiejar.New(nil) // never fails without options
	return &client{
		base: strings.TrimSuffix(base, "/"),
		http: &http.Client{
			Jar:     jar,
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12},
			},
		},
	}
}

// apiError is a refused API call. It keeps the status and the error fields that never carry input values.
type apiError struct {
	method, path string
	status       int
	// body is the answer as sent, which Error never prints: a check for a secret it should not hold reads it.
	body       []byte
	Code       string `json:"code"`
	Field      string `json:"field"`
	ServerTime string `json:"serverTime"`
	RetryAfter int    `json:"retryAfter"`
}

func (e *apiError) Error() string {
	s := fmt.Sprintf("%s %s: HTTP %d", e.method, e.path, e.status)
	for _, kv := range [][2]string{{"code", e.Code}, {"field", e.Field}, {"serverTime", e.ServerTime}} {
		if kv[1] != "" {
			s += " " + kv[0] + "=" + kv[1]
		}
	}
	return s
}

// call sends body as JSON and decodes a 2xx answer into out when out is not nil, or stores it in out when out is a
// *[]byte. Any other answer is an apiError.
func (c *client) call(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.do(req, path, out)
}

// withTimeout returns a copy of c, sharing its session, whose requests time out after d.
func (c *client) withTimeout(d time.Duration) *client {
	bounded := *c
	h := *c.http
	h.Timeout = d
	bounded.http = &h
	return &bounded
}

// do sends req, a request of path, with the CSRF token and handles the answer like call.
func (c *client) do(req *http.Request, path string, out any) error {
	method := req.Method
	if c.csrf != "" && method != http.MethodGet {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		e := &apiError{method: method, path: path, status: res.StatusCode, body: data}
		_ = json.Unmarshal(data, e) // the fields stay empty for a body that is not an API error
		return e
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = data
		return nil
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: decode the answer: %w", method, path, err)
	}
	return nil
}
