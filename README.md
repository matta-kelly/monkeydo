# monkeydo

monkeydo keeps a Linux host matching a git repository (dazoo). It reads a node's declaration, compares it with the host,
and changes only what differs. It checks each change after it applies it, and rolls back a change that fails its check.

Monkey see, monkey do: it does what git says.

```
dazoo checkout ──► monkeydo run ──► lanes, in order:  accounts → files → packages → releases → secrets → containers → units
(nodes/<node>/)    (one tick,         for each difference:  prove → apply → bring live → check health → (roll back)
                    one lock)
                         │
                         └──► tick.json, change_event lines (Loki), monkeydo_units.prom (Alloy)
```

A run (a **tick**) goes through one **lane** for each kind of thing a host has: accounts, files, packages, pinned
releases, secrets, Podman Quadlets and systemd units. On a node, dazoo's `dazoo-sync.service` runs the tick.

## How a run works

For each difference between git and the host, the engine takes the same steps:

1. **Prove**: check the change before it touches the host (for example `sshd -t`, `quadlet --dryrun`, or decrypting a
   secret).
2. **Apply**: make the change atomically.
3. **Bring live**: reload or restart what reads it.
4. **Check health**: confirm it took. For example, a sysctl value reads back, or a unit stays active with no restarts.
5. **Roll back**: if the check fails, restore that one change. The rest of the run stays.

Rules that hold for every lane:

- a run with nothing to change does nothing
- monkeydo keeps a record of what it owns (`/var/lib/monkeydo/record.json`). A thing removed from git is removed from the
  host. A thing monkeydo did not create is never touched
- the lanes always run in the order above, whatever order a node lists them in. Each lane needs the ones before it:
  for example, a timer (`units`) can fire a Quadlet's service (`containers`), and systemd refuses to start a timer whose
  unit is not loaded. The order is `laneOrder` in `cmd/monkeydo/main.go`
- one tick holds one lock (`/var/lib/monkeydo/lock`), so two ticks never run at once on a node
- secret values go on stdin only, never in arguments or logs
- in an account's home, monkeydo reads and writes only as that account

## What a run leaves behind

| Output | Where | What it holds |
| --- | --- | --- |
| tick status | `/var/lib/monkeydo/tick.json` (mode 0600) | When the tick ran, the version, the checkout's commit, and each lane's outcome. Each failure names its thing, its step (`plan`, `fix`, `healthy` or `rollback`) and its reason, so no reader parses the log. Also the releases the node holds (for an app, the version it runs), and the changes left for the next tick (`left`) |
| deploy events | the journal, identifier `monkeydo`, for Loki | `change_event` lines, one JSON object each (`engine/event.go`) |
| failed tick's output | `/var/lib/monkeydo/logs/<run>.log` (mode 0600) | The output of that tick only. Kept 30 days, as long as Loki keeps the line that points to it |
| unit metrics | `/var/lib/alloy/textfile/monkeydo_units.prom` | The units that should run, and their state ([below](#units-that-should-run)) |

### Releases in `tick.json`

`releases` lists each release the node holds:

- its app, build and digest. For an app this is the version that runs, never one that was only fetched
- the `revision` and `source` its OCI artifact names (the manifest's `org.opencontainers.image.revision` and `.source`
  annotations). Both are empty for a tarball
- whether this tick changed it: installed a program, or deployed an app

The releases lane keeps the two annotations beside the installed version (`.monkeydo-provenance`). So a held release
reports them with no registry call. `monkeydo status` shows each release, so you can trace a change from its push to
the running pod.

### Deploy events

Each tick writes these `change_event` lines:

- one line for each app the tick deployed (`step` "release": `app`, `version`, `verdict`, `duration_s`), written when its
  change ends. `pass` means that each unit of the app that the version moved was restarted on it and held, and that
  `current` then moved to it ([apps](#containers)). For a program with no unit, it means the program is installed
- a change of an app that failed is a line too: its release did not fetch (`error`), or a unit did not settle (`fail`)
- an app left for the next tick has no line. The tick that starts it writes it. A change of an app's settings alone is no
  deploy, and has no line when it holds
- then one line for the tick (`step` "total"). A tick that changes nothing writes only this
- every line has the `node`, `repo` "dazoo", the checkout's `commit`, and `event` "deployed". Only the total of a tick that
  left changes for the next one has `event` "operation": the node is not at the commit yet
- a total that is `fail` or `error` names `failed_check`, a `reason` (what broke, and how to recover), and a `log_ref`
  (`<node>:<path>`, the file in `/var/lib/monkeydo/logs`)
- a machine with no journal (`--root` another folder) writes no lines

The contract is crate's `share/change-event.schema.json`. The tests hold each line to it, and
fail when it is not there, so run them under crate, which gives every check its path in `$CRATE_CHANGE_EVENT_SCHEMA`.

## Lanes

| Lane | Source in the repo | What it keeps |
| --- | --- | --- |
| `accounts` | `nodes/<node>/accounts` | Users (home, subuid and subgid ranges, linger, login shell) and groups with their members. Never deleted |
| `files` | `nodes/_shared/etc/`, `nodes/<node>/etc/` | Files under `/etc`, each with the reload its kind needs |
| `packages` | `nodes/<node>/packages` | Debian packages. Only packages monkeydo installed are ever removed |
| `releases` | `nodes/<node>/releases/<name>` | Software another repo's CI published, pinned by digest |
| `secrets` | `nodes/<node>/secrets/` (`sealed/*.sops`, `files`, `openbao`) | Podman secrets (from SOPS seals or OpenBao), or secret files |
| `containers` | `nodes/<node>/`, `nodes/<node>/users/<account>/`, `nodes/<node>/apps/<app>/` | Quadlets for the system and for each account, and each app's run files from its release |
| `units` | `nodes/<node>/units` | systemd services and timers that run outside a container, enabled and running |

### accounts

An account line is `<name> [shell=<path>]`, for example `assembly shell=/bin/bash`.

- a new account gets the shell its line gives, or `/usr/sbin/nologin` when the line gives none
- at each tick, an account that exists is set to its line's shell (`usermod --shell`). So a shell changed by hand goes
  back to git's. A line with no shell leaves an existing account's shell as it is
- the shell must be in the node's `/etc/shells` (as chsh(1) requires), or the change fails before it touches the account
- an account declared twice is an error
- the name `containers` is rootful Podman's range for `UserNS=auto`, with no user

A group line is `group <name> [<member>,<member>...]`, for example `group crate-logs core,assembly`.

- a missing group is created (`groupadd --system`), and each declared member is added (`gpasswd`)
- the lane removes only a member it added that git no longer declares. So a system group such as `systemd-journal`
  keeps the members it has, and a declared member who was there before is left as it is
- a group is never deleted
- the record holds each group the lane made (`group:<name>`) and each member it added (`member:<group>:<user>`)
- a new membership reaches a process only after the process restarts

### files

- a changed unit file reloads systemd, and restarts the unit if it runs
- a file in `tmpfiles.d/` is applied with `systemd-tmpfiles --create`, so its folder exists at once, not only at the
  next boot
- a file in `sudoers.d/` is mode 0440, and its name has no dot. `visudo -cf` proves it before it goes in place, since
  one bad file stops all of sudo

### packages

Debian packages, by name. Only packages monkeydo installed are ever removed.

- a package is downloaded first, and then installed. The download may be ended at 60 seconds: apt keeps what it has, and
  the next tick goes on from there
- an install or a removal has all the time the tick has left, since a `dpkg` that is ended in the middle can need a repair
  by hand. With less than a minute left, it waits for the next tick

### releases

A release is a tarball (an https URL and its sha256) or an OCI artifact on a registry, pinned by digest.

The declaration is a folder, with one file for each release:

- the file is named as the release, and holds the release's comment and its one line
- the line's name must equal the file name. A file holds exactly one line
- anything else in the folder is an error: a folder, a link, a hidden file, or a name that is not a release name
- two releases that link the same program are an error
- a node whose lanes name `releases` but has no folder is an error, never "no releases". An empty list would read as
  every app leaving git, and the lane would remove them all
- a `releases` that is one file (the old format) is an error too

On the host:

- each version is kept at `/usr/local/lib/<name>/<version>`, with `current` and `prev` links
- an app's release (one with a folder in `apps/`) is only fetched here. `current` is the version the app runs, and the
  containers lane moves it, when the app's units run the new one. A fetched version that the app never took goes when the
  next one comes
- a version is published once: an app's version that comes back with another digest while it runs is refused
- the lane proves a release by its digest before it unpacks it. It refuses an archive path or link that leaves its
  folder
- the version before stays as `prev`, so a program that still runs from it keeps its files. Older versions are removed
- `bin=<path>[,<path>]` on a line links each program into `/usr/local/bin` through `current`, so every shell finds it.
  The lane never replaces a file there that it did not link

### secrets

A secret comes from a SOPS seal (`secrets/sealed/*.sops`, the node's secret zero) or from OpenBao (`secrets/openbao`),
never both. It becomes a Podman secret (in root's Podman or an account's), or a file. A change restarts its consumers:
the `.container` files that claim it (`Secret=`) and the `.kube` files whose YAML names it.

OpenBao:

- each line of `secrets/openbao` is the Podman secret's name, its path under the KV store `secret/`, and its field
- the file also names the store's `address` and its `login`: a sealed AppRole login (`{"role_id": ..., "secret_id":
  ...}`), used only to log in
- each tick logs in, reads each path, and loads each value that differs from the Podman secret
- a store that monkeydo cannot reach fails the tick and leaves every Podman secret as it is, so the node runs on the
  values it has
- `<account>/<name>` is the Podman secret `<name>` in that account's rootless Podman. The account's own Quadlets claim
  it, and its systemd restarts them. The node reads it with its own login, so an account needs no login of its own.
  Since seals are the node's secret zero, an account's secret comes from OpenBao only
- `<secret>:<key>` is one key of a Kubernetes `Secret` document. The lines that share `<secret>` make the Podman secret
  `<secret>`, which a `.kube`'s YAML reads by `secretKeyRef` (`kube play` takes a Podman secret only as a `Secret`
  document). Each value comes from its own path, so nothing is copied. An unchanged document is left alone. A key that
  monkeydo cannot read leaves the whole document as it is

Secret files are for a reader that takes a credential only from a file, such as Podman's registry login:

- each line of `secrets/files` is a secret's name (sealed or from OpenBao) and a path
- the path is absolute (written by root) or `~<account>/<path>` (written as that account). Mode 0600
- a file whose value OpenBao cannot give is left as it is

### containers

Quadlets in `nodes/<node>/` go to the system's `/etc/containers/systemd`. Those in `nodes/<node>/users/<account>/` go
to the account's `~/.config/containers/systemd`, in its own systemd.

**Apps.** An app is a release whose run files are Quadlets, shipped by its repo with nothing about the node:

- the run file is a `.kube` with the Kubernetes YAML it plays (`Yaml=`, `ConfigMap=`, each `<app>.yaml` or
  `<app>.<name>.yaml`), which crate ships from a repo's definition. It is the one shape whose
  [readiness gate](#the-readiness-gate) monkeydo reads, so an app's `.container` is a gap and refuses the scope. The one
  exception is a [job](#containers) (`Type=oneshot`, no `RemainAfterExit=yes`, no `[Install]`): its timer starts it and
  it ends, so it has no service to probe, and it may be a `.container`. dazoo's own Quadlets are not apps, and keep any
  shape
- git holds the node's side in `apps/<app>/`: one drop-in for each of the app's files, `<file>.container.d/<name>.conf`
  or `<file>.kube.d/<name>.conf` (network, ports, registry login, order)
- all go into `/etc/containers/systemd`. A new release or drop-in restarts only what it changed (a `.kube` when it or its
  YAML changes)
- an app is one change, whatever its units: its files are written, each unit they move is restarted and must settle, and
  then `current` moves to the version. If one unit does not settle, the whole app is put back. A unit that the new
  version lacks goes, and comes back, with the rest
- `current` moves last, so it names the version that runs. A tick that leaves the app, fails or is ended leaves it as it
  was, and the next tick takes the change again
- a release that did not fetch holds back only its own app, which stays at the version it runs
- an app with a unit that git declares stopped is deployed when the stop ends
- a unit that leaves git is stopped, and then its files go. One that does not stop keeps them all: the change fails, the
  unit is started again, and the next tick tries again
- an app is in one scope: the system's, or one account's
- each app file runs in its own user namespace: its drop-in must set `UserNS=auto`, and an app file that sets `UserNS`
  is refused, in `check` and on the node

**Jobs.** A job is a container its timer starts, as a CronJob is to a Deployment:

- a Quadlet with `Type=oneshot`, no `RemainAfterExit=yes` and no `[Install]`
- beside a timer in `etc/systemd/system/` that `units` lists
- a change to the job, or to a secret it claims, is written and never starts it. Its next run takes the change. A run
  that fails leaves its unit failed

**One restart for each unit in a tick.** The lane writes all of a unit's files first (its Quadlet file, its drop-ins,
the lane's readiness drop-in, the YAML it plays), then restarts it once. Each gated start waits for its probe, so a
restart for each file would double a tick that touches several apps. If the unit does not settle, every file of it is
put back and the unit restarts on them: one failure, named by the Quadlet file. A build that a container uses is put
back with the container.

**An account that leaves git.** When `nodes/<node>/users/<account>/` leaves git, its lane still runs while the record
holds anything of it. It stops each unit and removes each file it wrote, as for one file that leaves git. A removal
that fails is put back and tried again at the next tick. It never removes data: the account's Podman volumes, secrets,
images and networks stay until the operator removes them by hand. The account itself stays while `accounts` lists it.

### units

- a unit's file comes from the `files` lane (`etc/systemd/system/`) or from a package
- list a timer, not the oneshot service it fires. A oneshot ends inactive, so it never reads as running
- only units monkeydo started are ever stopped
- `stop <unit> <reason>` keeps a unit stopped on purpose ([below](#a-stop-on-purpose))
- a unit whose file left git is left clean. Each tick resets the failed state of a not-found unit whose file git once
  declared for the node, and of no other unit

## The readiness gate

**The point:** a deploy is judged by its unit, so an app that cannot serve must fail its unit. The gate makes
`systemctl restart` return only when the app serves, and fail when it never does.

### How it works

Every app is a `.kube` pod.

1. Quadlet makes a `.kube` unit `Type=notify`.
2. `podman kube play` turns each container's `livenessProbe` into a health check.
3. The pod annotation `io.containers.sdnotify: healthy` holds the unit's READY until that check passes.

If the app never becomes ready, the restart fails. The lane rolls the change back (its files, then a restart on them),
and the deploy is `fail`, with the reason in the event. A pod with no probe, or with no annotation, is READY as soon as
it starts, so a deploy that cannot serve would read `pass`. The lane refuses such a pod ([below](#the-gates-refusals)).

### Readiness, not liveness

The field Podman reads is `livenessProbe` (`kube play` has no `readinessProbe`). monkeydo uses it as a readiness probe:
it gates a start, and never acts on an app that runs.

Why this matters: in Kubernetes, a liveness probe that fails restarts the container. Podman does the same when the pod's
`restartPolicy` is `Always` or `OnFailure` (it sets the health check's on-failure action to restart:
`setupLivenessProbe` in `pkg/specgen/generate/kube/kube.go`). That killed a healthy app:

```
slow node ─► probe fails 5 times in a row ─► Podman restarts the container ─► the pod goes down
         ─► the unit ends inactive with exit 0 ─► nothing restarts it
```

So the rule is:

- the pod's `restartPolicy` is `Never`. The health check only marks the container, and Podman takes no action
- systemd owns the restarts. The lane gives the unit `Restart=always`, so a pod that stops comes back

### The YAML an app needs

These are the only lines. The unit's settings are the lane's.

```yaml
metadata:
  annotations:
    io.containers.sdnotify: healthy     # the unit is READY when the probe passes
spec:
  restartPolicy: Never                  # the probe marks the container, and Podman acts on nothing
  containers:
    - name: <each container>
      livenessProbe:                    # the field Podman reads; here it is the readiness probe
        exec: { command: [...] }        # or httpGet, tcpSocket
        initialDelaySeconds: <s>        # the start's patience: failures in it do not count
        periodSeconds: <s>
        timeoutSeconds: <s>
        failureThreshold: <n>
```

### What the gate does

- **A probe that never passes.** The start fails at the unit's `TimeoutStartSec`, since with `Never` nothing else ends
  it (measured: a start with a 40-second timeout ended at about 50 seconds, the stop included). With `Always` or
  `OnFailure` the start ends sooner, because Podman restarts the unhealthy container and the unit fails when its
  container stops before READY. But that is the risk above, and the lane refuses it.
- **The reason.** For a gated unit that did not start: `<unit> did not become ready: its readiness probe did not pass
  within <time>`. For a start that fails for another reason (for example, an image that does not pull): `<unit> failed
  to start (<what systemd said>)`. Both add the app's last lines from the unit's journal since the restart:
  - the lines that say an error (error, fatal, panic, exception, cannot, refused, denied, and the like), else the last
    lines
  - at most 4 lines and 220 characters, without systemd's and Podman's own lines
  - the whole reason stays within the contract's 500 characters
  - `failed_check` is `containers:<file>`, and the app's line names its app and version
- **A new release.** A change of a `.kube`'s YAML restarts its unit, and puts the YAML back when the unit does not become
  ready.

### What `unhealthy` means after a start

A container Podman marks `unhealthy` has had `failureThreshold` checks in a row that failed or did not finish within
`timeoutSeconds`. With `Never` it is only a mark: the app keeps running, the unit stays active, and nothing restarts.
monkeydo judged the app at READY, so the mark is of no use to it after the start.

To tell the two kinds of failure apart, read the health log (`podman inspect <container> --format
'{{json .State.Health.Log}}'`):

| Kind | Exit status | Health log |
| --- | --- | --- |
| the check ran and failed | the check's own status | the check's own status |
| the check could not finish (past its timeout, or the container is not running) | 125 (`healthcheck command exceeded timeout`) | `ExitCode: -1` |

A slow node makes the second kind: a probe that does real work runs past its timeout.

### The start timeout and the restarts

A probe takes this long to fail:

```
initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)
```

These are Podman's start period, retries, interval and timeout. Where a field is not set, Kubernetes's defaults apply:
10s, 3 and 1s. The start must outlast that, or systemd ends it first and the reason is a timeout, not the app's.

The lane writes its own drop-in, `<file>.kube.d/00-monkeydo-readiness.conf`. Its name sorts first, so a drop-in of git's
comes after it.

| Setting | Why | Written for |
| --- | --- | --- |
| `TimeoutStartSec` = the probe's fail time + 30s | the start includes the image pull and the pod's creation. With `Never`, nothing else ends a start whose probe never passes | every gated pod |
| `Restart=always`, `RestartSec=5`, `StartLimitBurst=5`, `StartLimitIntervalSec=600` | a pod that stops comes back. One that cannot stay up ends failed after 5 starts in 10 minutes, where the failed-unit alert sees it | every `Never` pod, gated or not (Podman restarts nothing of it), and every gated pod of any policy (its unit ends inactive when Podman takes the container down) |

- a pod with `Always` or `OnFailure` and no gate keeps Podman's own restart, and gets none of these. The lane refuses
  both, so only the self-test plays one
- for each key git sets, git's value stands and the lane writes only the rest. If git sets `Restart=`, all the restarts
  are git's
- git's `TimeoutStartSec=` stands, whatever it is. If it is shorter than the pod needs, the lane refuses the scope, by
  app, with both times. `infinity` gets 5 minutes
- each restart of an app gets the start timeout systemd has for its unit plus 45 seconds, in place of the node's 60: a
  deploy, a put-back, a changed secret and the `restart` verb. There is one way to restart a unit and wait for it
  (`units.Restart`), which asks systemd: no other code has the verb. So a start that ends at its timeout can be stopped,
  and the unit's verdict comes before any limit of monkeydo's
- the 10-second settle window starts after the restart returns, when the pod is already healthy, so it needs no change

### The tick limit

systemd ends the tick at the `TimeoutStartSec` of dazoo's `dazoo-sync.service` (300 seconds today), even in the middle of
a deploy. The lane reads that limit from `nodes/mutable/_sync/dazoo-sync.service` in the checkout, so the two cannot
drift. A checkout without that file is held to 300 seconds.

**The probe must fit.** A gated pod's probe must fail within the limit less 90 seconds: 30 for the start's own margin,
and 60 for the rest of the tick (the git fetch, up to 15 seconds, the other lanes, and each change's 10-second settle
window). Today that is 210 seconds, and a probe that fails in exactly 210 fits. For a probe that takes longer, the lane
refuses the scope with this line:

```
<app>: its probe takes <fail> to fail (initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)), longer than the tick can wait, <limit less headroom> (dazoo-sync.service TimeoutStartSec=<limit>, less 90s); a deploy that cannot serve ends the tick, not the probe
```

The drop-in's longer start does not help here: it keeps the unit's verdict ahead of the unit's own timeout, but the
tick's limit is nearer.

**The downloads leave time for the rest.** All the downloads of the releases lane together get a third of the limit (100
seconds today), and none runs after two thirds of it. Each gets an equal part of what is left, so one that hangs does not
stop the others: it fails and is tried again at the next tick. A download the tick has no time to begin is left for the
next tick.

**A unit that does not fit waits.** The containers lane gets the tick's limit less 30 seconds (for the git fetch before
it, and the units lane, record and events after it). Before it writes a unit's files, it asks whether the unit can start
in the time left: a gated pod's start timeout plus the stop after it, or about 30 seconds for any other unit. An app of
several units needs the sum of theirs. A unit
that does not fit is left as it was, files and all, for the next tick:

```
monkeydo: containers: /etc/containers/systemd/board.kube: left for the next tick: board.service may need 2m33s to start and the tick has 1m12s left
```

- this is not a failure. The total line is a pass of `event` "operation" whose `reason` says what it left (`2 changes left for the next tick,
  for want of time (the tick's limit): a.kube, b.kube`), and `tick.json` lists them in `left`
- the first unit of a tick always runs. A unit that alone needs more than the tick has is the probe rule's to refuse,
  and never deploying it would be worse

**The apps of a release start together.** The lane writes one app at a time, then restarts and judges up to 8 apps at
once (`Together` in `engine/engine.go`), so a release takes as long as its slowest app and not the sum of them. Each app
still passes, or fails and is rolled back, alone. systemd keeps the order between units: an app with `After=` on another
starts when the other's start ends. Any other change (a Quadlet of dazoo's, a network, a file that goes) waits for the
deploys before it, and is judged before the next change.

**One slow start holds the node.** The lanes run one after the other, under one lock. A start that takes its probe's
whole time (hearsay-bay's is 1930 seconds, 32 minutes) keeps the later lanes waiting, and the node's next tick says
`another tick is running`. Other nodes do not wait. Only a pod that cannot serve takes that long: a pod that serves is
READY at its first passing check. The node's tick timer must allow the longest start of any app the node runs.

### The gate's refusals

A deploy the gate does not hold reads `pass` when its app cannot serve. So the lane checks each app's run file and every
`.kube` it renders, and each problem is a line:

| Line | When |
| --- | --- |
| `<app>: <file> is a .container, and an app runs as a .kube, the one shape whose readiness gate monkeydo reads; ship it as a .kube (...)` | an app's release ships a `.container` that is not a job (`units.Job`). The gate is read only in a `.kube`, so its deploy would read pass when it cannot serve. dazoo's own Quadlets are not checked |
| `<app>: no readiness gate; a deploy that cannot serve reads pass` | some container has no `livenessProbe`, or the pod has no `io.containers.sdnotify: healthy` |
| `<app>: volume <name> at <path> has no :U; a new uid range loses write access` | the pod runs under `UserNS=auto` (in its file or a drop-in) and mounts a `persistentVolumeClaim` whose `mountPath` has no `:U`. Podman gives a volume to a new uid range only while it is empty, so the next range cannot write the data |
| `<app>: restartPolicy is Always, not Never: podman restarts a container whose probe fails, so a slow spell kills the app` | the pod has a probe and its `restartPolicy` is not `Never` (or it has none) |
| (start timeout) | a gated pod's own `TimeoutStartSec=` is shorter than its probe needs |
| (probe fail time) | a gated pod's probe takes longer to fail than the tick can wait ([above](#the-tick-limit)) |
| (probe fail time, together) | the gated pods of one app, which start in one change, together take longer to fail than the tick can wait |

One line refuses the whole scope (the system's, or the account's): the lane fails at its `plan` step and changes
nothing, so the apps that run stay as they are until git has every gate. The reason is
`refused, since a deploy that cannot serve reads pass: ` and the lines, joined by `; `. It is in the tick's log,
`tick.json` and the total's `change_event`.

`monkeydo check` prints each line as `monkeydo: check <node>: <scope>: gap: <line>` and fails, so dazoo's check
(`checks/monkeydo`, run by the monkeydo the node's pin names) refuses a change that would make one. A new monkeydo with a
stricter rule is refused there too, at its pin, before it reaches the node.

### Podman does not document the annotation

No man page mentions `io.containers.sdnotify` (`podman-kube-play(1)` and `podman-systemd.unit(5)`: on docs.podman.io,
in the repository at v5.4.2 and at main, and as installed with 5.4.2). The nearest documented form is a `.container`'s
`Notify=healthy`, and `[Kube]` has no such key. The reference is the source (podman 5.4.2): `sdNotifyAnnotation` in
`pkg/domain/infra/abi/play.go` and `getSdNotifyMode` in `pkg/domain/infra/abi/play_utils.go`.

So the guard is a test, `TestRealPodGate` (`just check-podman`), which runs a real pod under rootless Podman and the
user's systemd. crate's check container has neither and skips it, so run it by hand when Podman is upgraded. Each node
also runs the same cases each night ([the self-test](#the-self-test)).

## Units that should run

An alert on a failed unit sees only what systemd calls failed. A unit that stops cleanly ends inactive (exit 0) and
stays so. A unit that is not on the node is never seen at all. So each tick says which units should run, and an alert
asks which of them do not.

After its lanes, each tick writes `monkeydo_units.prom` in Alloy's textfile folder (`/var/lib/alloy/textfile` under
`--root`, when that folder is there). `--textfile PATH` writes it elsewhere, and `--textfile none` writes it nowhere.

```
monkeydo_unit_expected{scope="root",unit="board.service"} 1
monkeydo_unit_expected{scope="root",unit="old.service",reason="moved to the new host"} 0
monkeydo_unit_state{scope="loke",unit="loke.service",state="active"} 1
```

**`monkeydo_unit_expected`** is 1 for each unit the lanes keep that should be active:

- each `.container` and `.kube` the containers lane renders (the system's and each account's, apps included), and each
  unit the units lane lists
- less what is normally inactive, read from the unit as systemd has it, never from a list: a `Type=oneshot` service that
  does not stay active (`RemainAfterExit=no`), and a service that a timer, a path or a socket starts (`TriggeredBy`). A
  job is the same
- a unit in git that systemd has not loaded is still expected, and its state says `not-found`: it is the unit that is
  missing
- a unit that left git has no series
- a declared stop is 0, with its reason

**`monkeydo_unit_state`** is each of those units' `ActiveState` in its own systemd, as monkeydo read it at the tick. It
exists because node_exporter's systemd collector reads only the system's systemd, and only names its filter lets through
(`[a-z][a-z0-9@_.-]{0,40}` and a unit suffix). So an account's units (loke's, in `user@1001`) are not in
`node_systemd_unit_state` at all. For the system's units the alert reads node_exporter's own state, which is live.
monkeydo's is as old as the tick.

### A stop on purpose

Declare it in git, in the node's `units` file, beside the units that run:

```
stop <unit> <reason>
stop <account>/<unit> <reason>
```

- the reason is required, in plain words. It goes on the metric (cut to 60 characters), so a dashboard shows the stop
  with its reason, and nothing is only silenced in Grafana
- a stop can name any unit of the system's systemd (a Quadlet's or a listed one), or of an account's, with the account
  before a slash
- the units lane stops it, at every tick, when it runs. The containers lane writes its file when git changes it, and
  never starts or restarts it
- a unit cannot be both listed to run and declared stopped
- when a `stop` line leaves git, the units lane starts the unit once. An account that is not on the node yet takes its
  stop at a later tick

monkeydo does not start a unit that is inactive and not declared stopped. Starting is the operator's act (`monkeydo
restart`, after the operator says yes). `Restart=always` covers a crash (a gated pod gets it from the lane), and a unit
that still stays down is an alert, which is what the metric is for.

## The self-test

crate's check cannot run the real-pod tests, and the Podman that matters is each node's own. So each node runs the same
cases each night: `monkeydo selftest`, from dazoo's `monkeydo-selftest.timer` (04:30, with up to 10 minutes of jitter).

- it plays throwaway pods (`mdst<pid>`) in the rootless Podman of an account, `selftest`, that has no other Quadlets
- it drives them through the lane as a tick does for an account, so it never touches the system's folder or any app
- at the end the lane removes them as for an account that leaves git, then `podman pod rm -f`
- it takes none of the tick's locks, so a tick can run beside it
- a run takes about 8 minutes, and prints each case

| Case | Setup | Expected |
| --- | --- | --- |
| `gate-passes` | annotation, `Never`, a probe that passes | the restart returns healthy, the change holds |
| `gate-fails-rolls-back` | a probe that never passes | the start ends at `TimeoutStartSec`, the change fails at the healthy step with the probe and the app's line in the reason, the YAML is put back, the deploy is a fail |
| `ungated-is-refused` | no annotation, a failing probe | refused at the plan step with the line, the app that runs stays as it is |
| `gate-recovers` | a passing probe again | the change holds |
| `probe-fails-after-ready-keeps-the-app` | after READY the probe fails far past `failureThreshold`, then times out (exit 125, `ExitCode -1`) | the app runs, the unit stays active with no restart, the container is `unhealthy` |
| `crash-after-ready-comes-back-by-systemd` | the container is killed after READY | the pod comes back healthy through `Restart=always`, within the start limit |
| `restart-always-kills-the-app` | what the gate replaces: `Always`, git's `Restart=no`, a probe that fails after READY | the lane refuses the pod and says why. Played with the gaps let through (the self-test's lane alone can): Podman restarts the container, the pod goes down, the unit ends inactive. If a new Podman stops doing this, the case fails: look at the design again |
| `slow-start-gets-timeout-drop-in` | an app ready at 95 seconds, past systemd's 90 | it gets its `TimeoutStartSec` drop-in and holds |
| `cleanup` | | nothing of the test is left in the account |
| `setup` | | the self-test could not begin (the account has other Quadlets, the image does not pull) |

With `--textfile` it writes these metrics, each with the Podman version as a label: `monkeydo_selftest_ok` (1 when every
case passed), `monkeydo_selftest_last_success_timestamp_seconds` (kept from the file before when a run fails) and
`monkeydo_selftest_case_ok{case=...}`.

A failed case is a finding, not a failed run. The exit status is 1, which the timer's service takes as success, so the
metric carries the finding.

## Usage

`monkeydo help` is the one full list of the verbs and their flags. In short:

```
monkeydo run      --checkout DIR --node mutable/<name> [--lanes accounts,...] [--root /] [--state /var/lib/monkeydo] [--textfile PATH|none]
monkeydo check    --checkout DIR --node mutable/<name> [--quadlet GENERATOR] [--releases OCI-LAYOUT]
monkeydo pins     --checkout DIR --node mutable/<name>
monkeydo status   [<scope>] [--json]
monkeydo ps       <scope> [--json]
monkeydo logs     <scope> <unit> | --container <name>  [--lines N] [--since T] [--json]
monkeydo restart  <scope> <unit> [--json]
monkeydo rm       <scope> <name>... [--json]
monkeydo selftest [--account selftest] [--textfile PATH] [--state /var/lib/monkeydo]
monkeydo version
```

### run

The tick: it applies the lanes to the host.

- `--lanes` names the lanes to run. With no `--lanes`, only `files` runs. The lanes always run in their fixed order
- `--root` is another folder that stands for `/`. `--state` is another record folder

### check and pins

`check` proves a declaration from the commit alone. Its verdict never depends on the machine it runs on, and it holds no
credential.

- it renders each scope (the system's and every account's) as the lane would, on a scratch root that the commit makes
- each app's release is installed from `--releases`: an OCI image layout of the releases, fetched before the check. Each
  blob is proved by its pinned digest
- the scratch root has a passwd with each account git keeps
- with `--quadlet`, it also validates every Quadlet render with that generator

`pins` prints one app release a line: its registry ref or URL, and its digest. It reads git only, so the fetch that
fills `--releases` runs outside the check, with its own login.

### What runs now: status, ps and logs

These show what runs on the node now, and change nothing.

- a scope is `root` (the system's systemd and root's Podman) or an account with Quadlets in git
- each verb reads the node's own checkout (`/var/lib/dazoo/repo`), its name (`/etc/dazoo/sync.env`) and its state
  (`/var/lib/monkeydo`). No verb takes a path, so they can run as root for a caller who is not (through sudo)
- every scope, unit and container a caller names must be one monkeydo knows: a unit git declares for the scope or the
  last tick installed, or a container of the scope's Podman
- `status` gives each unit as declared and as installed. A unit that is declared and not installed is one the last tick
  could not install, and `status <scope>` gives that tick's step and reason (from `tick.json`)
- `logs`: `--lines` is 100 by default, at most 2000. `--since` is an RFC 3339 time, or a duration back from now (`1h`,
  `30m`)
- with `--json`, each verb prints one JSON object of monkeydo's own shape. An error is `{"outcome", "reason"}`, its
  reason says the next step, and the exit status is 1

### Acting on what runs: restart and rm

Both undo themselves, and both are refused while a tick runs (`not_finished`): each takes monkeydo's lock with no wait.

- `restart` restarts a unit the last tick installed, and judges it as a tick judges a change: active after its window,
  never failed, no restart of its own. Not a job, a template, or the tick's own unit
- `rm` removes only a container or pod that does not run and that a unit of the scope made. Its unit makes it again at
  its next start. Never a running one, one no unit made, a volume, an image, a secret or a network

A commit to git changes what runs. A verb never does.

### Exit status

| Status | Meaning |
| --- | --- |
| 0 | Done: the host matches git |
| 1 | `run`: a lane refused its input, or a change failed and was rolled back (the log names it). A verb: `not_found`, `refused`, `not_finished` or `failed` |
| 2 | monkeydo could not run: usage, another run holding the lock, or the record |

## Development

| Command | Does |
| --- | --- |
| `just check` | The four commands below, in the workspace. crate's merge queue runs the same four |
| `just run just format` | gofmt, and shfmt for the shell scripts |
| `just run just lint` | golangci-lint (`.golangci.yml`), and shellcheck for the shell scripts |
| `just run just types` | The compiler and go vet |
| `just run just test` | go test, without the real-pod tests |
| `just up`, `just down` | Make this checkout's crate workspace, or remove it |
| `just build [version]` | The binary, at `dist/monkeydo/bin/monkeydo` |
| `just check-podman` | The real-pod tests: the self-test's cases (`MONKEYDO_REAL_PODMAN=1`) |

- a step only reads. The comment above it in the `justfile` gives its fix command
- the steps run in the crate workspace (`just run <command>`), which holds the tools, at the versions
  `.crate/Containerfile` pins, and the change_event contract the tests check against
- `just check-podman` needs rootless Podman and the user's systemd. It writes the user's `~/.config/containers/systemd`,
  and refuses to run where another Quadlet is
- the YAML of a `.kube` is read with `go.yaml.in/yaml/v3`, vendored in `vendor/`. With `GOTOOLCHAIN=local` in the
  `Containerfile`, the build and the check reach no network

### Ship

1. A change lands on main through crate's merge queue on the server (`crate land`).
2. Each move of main whose commits ask for a release (Conventional Commits) is tagged `v<x.y.z>` by crate.
3. crate builds the binary at that version (`Containerfile`; the build fails when the binary does not report that
   version) and publishes it as an OCI artifact, `ghcr.io/matta-kelly/monkeydo:<x.y.z>`.
4. crate prints its pin line, the pin a node takes in dazoo. dazoo's bootstrap (`nodes/mutable/_sync/apply.sh`) installs
   `monkeydo/bin/monkeydo` and `monkeydo/VERSION` from it.

### Code layout

| Folder | What it is |
| --- | --- |
| `cmd/monkeydo/` | The command: the verbs, the tick, events, unit metrics, the self-test verb |
| `engine/` | The run, its record, `tick.json`, and the change_event lines |
| `lanes/` | One package for each lane |
| `units/` | Restart and health checks for systemd units |
| `node/` | The only code that touches the host |
| `live/` | What runs now: `status`, `ps`, `logs`, `restart`, `rm` |
| `expect/` | The units that should run, as metrics |
| `internal/` | For tests only: the change_event contract check, a JSON Schema checker, and a helper that writes a releases folder |

## Status

Not built yet: commands for immutable images.
