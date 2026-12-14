# monkeydo

monkeydo keeps a Linux host matching a git repository. It reads a node's declaration (its files, packages, pinned
releases, accounts, systemd units, secrets and Podman Quadlets), compares it with the host, and changes only what differs. Each change is checked after it
is applied, and a change that fails its check is rolled back on its own.

Monkey see, monkey do: it does what git says.

## How it works

A run goes through each **lane**, one per kind of thing a host has. For every difference between git and the host, the
engine takes the same steps:

1. **Prove**: check the change before touching the host (for example `sshd -t`, `quadlet --dryrun`, or decrypting a
   secret).
2. **Apply**: make the change atomically.
3. **Bring live**: reload or restart what reads it.
4. **Check health**: confirm it took, such as a sysctl value reading back or a unit staying active with no restarts.
5. **Roll back**: if the check fails, restore that one change. The rest of the run is kept.

A run with nothing to change does nothing. monkeydo keeps a record of what it owns, so a thing removed from git is
removed from the host, and nothing it did not create is touched.

Each run leaves its status in `/var/lib/monkeydo/tick.json` (mode 0600, beside the record): when it ran, the version
and the checkout's commit, and each lane's outcome, with each failure's thing, its step (`plan`, `fix`, `healthy` or
`rollback`) and its reason. It says why a thing is not on the node, so no reader parses the log.

It also lists the releases the node holds (`releases`): each one's app, build and digest, the `revision` and `source`
its OCI artifact names (the manifest's `org.opencontainers.image.revision` and `.source` annotations, empty for a
tarball), and whether this tick changed it. The lane keeps the two annotations beside the installed version
(`.monkeydo-provenance`), so a held release reports them with no registry call. `monkeydo status` shows each release,
so a change is traced from its push to the running pod.

Each run also writes its deploy to the journal, for Loki, as `change_event` lines (identifier `monkeydo`, one JSON line
each, `engine/event.go`): one for each app the run deployed: a release whose version it changed, or an app one of whose changes failed, a release or a
Quadlet that runs it, so a container that does not settle names its app (`step` "release": `app`, `version`, `verdict`,
`duration_s`; its verdict is its worst change), then one for the run (`step` "total"), all with `event` "deployed", the `node`, `repo` "dazoo" and the
`commit` of the checkout it applied. A run that changes nothing writes only its total. A total that is `fail` or `error`
names `failed_check` and a `reason` (what broke, and how to recover), and its `log_ref` is `<node>:<path>`, a file in
`/var/lib/monkeydo/logs` that holds that run's output only, kept 30 days. The contract is dazoo's
`nodes/immutable/zookeeper/loki/change-event.schema.json`, which crate gives every check at `$CRATE_CHANGE_EVENT_SCHEMA`;
the tests hold each line to it, and fail when it is not there, so run them under crate (`crate run scripts/check.sh`). A machine with no journal (`--root` another folder) writes none.

## Lanes

| Lane | Source in the repo | What it keeps |
| --- | --- | --- |
| `accounts` | `nodes/<node>/accounts` | Users with a home, subuid and subgid ranges, linger, and the login shell git gives, and groups with their members. Never deleted. The name `containers` is rootful Podman's range for `UserNS=auto`, with no user |
| `files` | `nodes/_shared/etc/`, `nodes/<node>/etc/` | Files under `/etc`, each with the reload its kind needs. A changed unit file reloads systemd and restarts the unit if it runs. A file in `tmpfiles.d/` is applied with `systemd-tmpfiles --create`, so its folder exists at once, not only at the next boot. A file in `sudoers.d/` is mode 0440, its name has no dot, and `visudo -cf` proves it before it is in place, since one bad file stops all of sudo |
| `packages` | `nodes/<node>/packages` | Debian packages. Only packages monkeydo installed are ever removed |
| `releases` | `nodes/<node>/releases/<name>` | Software another repo's CI published, pinned by digest: a tarball's https URL and sha256, or an OCI artifact on a registry. Kept at `/usr/local/lib/<name>/<version>`, with `current` and `prev` links. A line's `bin=<path>[,<path>]` links each program from `/usr/local/bin` through `current`, so every shell finds it; a file there the lane did not link is never replaced |
| `secrets` | `nodes/<node>/secrets/sealed/*.sops`, `nodes/<node>/secrets/files`, `nodes/<node>/secrets/openbao` | SOPS-sealed values, or values read from OpenBao, loaded as Podman secrets in root's Podman or an account's, their containers restarted on a change; or, where `files` lists them, written as files, mode 0600 |
| `containers` | `nodes/<node>/`, `nodes/<node>/users/<account>/`, `nodes/<node>/apps/<app>/` | Quadlets for the system and for each account, in its own systemd; and each app's run files from its release, with the node's drop-ins |
| `units` | `nodes/<node>/units` | systemd services and timers that run outside a container, enabled and running. Only units monkeydo started are ever stopped. A line `stop <unit> <reason>` keeps a unit stopped on purpose (below) A unit whose file left git is left clean: each tick resets the failed state of a not-found unit whose file git once declared for the node, and of no other |

A node's releases are a folder, a file for each release, named as the release: its comment and its one line. The line's name
must equal the file name, and a file holds one line, no more and no fewer. Anything in the folder that is not a plain
release file (a folder, a link, a hidden file, a name that is not a release name) is an error, as is a program
two releases both link. A node whose lanes name `releases` and has no folder is an error, never
"no releases": an empty list would read as every app having left git, and the lane would remove them all. A `releases` that is one file is an error too.

A release is proved by its digest before it is unpacked, and an archive path or link that leaves its folder is refused.
The version before stays as `prev`, so a program still running from it keeps its files; older versions are removed.

A unit's file comes from the `files` lane (`etc/systemd/system/`) or from a package. List a timer, not the oneshot
service it fires: a oneshot ends inactive, so it never reads as running. The lanes run in the table's order, whatever order
a node lists them in, `units` last: a timer can fire a Quadlet's service, which the `containers` lane makes, and systemd refuses to start a timer
whose unit is not loaded.

A job is a container its timer starts, as a CronJob is to a Deployment: a Quadlet with `Type=oneshot`, no
`RemainAfterExit=yes` and no `[Install]`, beside a timer in `etc/systemd/system/` that `units` lists. A change to the
job, or to a secret it claims, is written and never starts it: its next run takes the change, and a run that fails
leaves its unit failed.

A line `<name> [shell=<path>]` in `accounts` declares an account, as `assembly shell=/bin/bash`. A new account gets
the shell its line gives, or `/usr/sbin/nologin` when the line gives none. An account that exists is set to its line's
shell at each tick (`usermod --shell`), so a shell changed by hand goes back to git's; a line with no shell leaves an
existing account's shell as it is. The shell must be in the node's `/etc/shells`, as chsh(1) requires, or the change
fails before it touches the account. An account declared twice is an error.

A line `group <name> [<member>,<member>...]` in `accounts` declares a group, as `group crate-logs core,assembly`. A group
that is missing is created (`groupadd --system`), and each declared member is added (`gpasswd`). The lane adds the
members it declares and removes only a member it added and git no longer declares, so a system group such as
`systemd-journal` keeps the members it has, and a declared member who was there before is left as it is. A group is
never deleted. The record holds a group the lane made (`group:<name>`) and each member it added
(`member:<group>:<user>`). A new membership reaches a process only after it restarts.

A secret file is for a reader that takes a credential only from a file, such as Podman's registry login. Each line of
`secrets/files` is a secret's name, sealed or from OpenBao, and a path: absolute, written by root, or `~<account>/<path>`,
written as that account. A file whose value OpenBao cannot give is left as it is.

A secret from OpenBao is a line of `secrets/openbao`: the Podman secret's name, its path under the KV store `secret/`,
and its field. The file also names the store's `address` and the `login`: a sealed AppRole login, `{"role_id": ...,
"secret_id": ...}`, used only to log in. Each tick logs in, reads each path, and loads a value that differs from the
Podman secret, as a sealed one is. A name comes from a seal or from OpenBao, never both. A store that cannot be reached
fails the tick and leaves every Podman secret as it is, so the node runs on the values it has.

A name `<account>/<name>` in `secrets/openbao` is the Podman secret `<name>` in that account's rootless Podman, claimed by
the account's own Quadlets and restarted by its systemd. The node reads it with its own login, so an account needs no
login of its own. Seals are the node's secret zero, so an account's secret comes from OpenBao only.

A name `<secret>:<key>` in `secrets/openbao` is one key of a Kubernetes `Secret` document: the lines that share
`<secret>` make the Podman secret `<secret>`, the document with each key's value, which a `.kube`'s YAML reads by
`secretKeyRef` (`kube play` takes a Podman secret only as a `Secret` document). Each value comes from its own path, so
nothing is copied. An unchanged document is left alone; a key that cannot be read leaves the whole document as it is.

A secret's consumers are the `.container` files that claim it (`Secret=`) and the `.kube` files whose YAML names it.

An app is a release whose run files are Quadlets: its repo ships them, with nothing about the node. They are
`.container` files, or a `.kube` file with the Kubernetes YAML it plays (`Yaml=`, `ConfigMap=`, each `<app>.yaml` or
`<app>.<name>.yaml`), which crate ships from a repo's definition. git holds the node's side in
`apps/<app>/<file>.container.d/<name>.conf` or `<file>.kube.d/<name>.conf`, one drop-in for each of the app's
containers and kube files (network, ports, registry login, order). All of them go into `/etc/containers/systemd`, so a
new release or drop-in restarts only what it changed (a `.kube` when it or its YAML changes), and a unit that does not
settle is put back. Each app container and kube file runs in its own user namespace: its drop-in must set
`UserNS=auto`, and an app file that sets `UserNS` is refused, in `check` and on the node.

An account's Quadlets leave the node with its folder. When `nodes/<node>/users/<account>/` leaves git, the account's
lane runs while the record holds anything of it: it stops each unit and removes each file in the account's
`~/.config/containers/systemd`, as it does for one file that leaves git, and a removal that fails is put back and tried
again on the next tick. It removes only what it wrote, never data: the account's Podman volumes, secrets, images and
networks stay, and an operator removes them by hand when the data is to go. The account itself stays while `accounts`
lists it.

### The readiness gate

A deploy of an app is judged by its unit, so an app that cannot serve must fail its unit. Every app is a `.kube` pod. Quadlet
makes a `.kube` unit `Type=notify`, and `podman kube play` turns each container's `livenessProbe` into a health check.
The pod annotation `io.containers.sdnotify: healthy` holds the unit's READY until that check passes. So `systemctl restart`
returns when the app serves, and fails when it never does: the lane rolls the change back (its files, then a restart on
them) and the deploy is `fail`, with the reason in the event. A pod with no probe, or with no annotation, is READY as soon
as it starts, and a deploy that cannot serve reads `pass`.

The word is readiness, not liveness. The field Podman reads is `livenessProbe` (`kube play` has no `readinessProbe`), and in
Kubernetes a liveness probe that fails restarts the container, which Podman does too when the pod's `restartPolicy` is
`Always` or `OnFailure` (it sets the health check's on-failure action to restart: `setupLivenessProbe` in
`pkg/specgen/generate/kube/kube.go`). That killed a healthy app: its probe failed 5 times in a row on a slow node, Podman
stopped the container and started it again, the pod went down with it, and its unit ended inactive with exit 0, which
nothing restarts. monkeydo uses the probe as a readiness probe: it gates a start, and never acts on an app that runs. So:

- the pod's `restartPolicy` is `Never`, so the health check only marks the container and Podman takes no action on it;
- systemd owns the restarts: the lane gives the unit `Restart=always`, so a pod that stops comes back (below).

The YAML an app needs, and the only lines (the unit's settings are the lane's):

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

What `unhealthy` means then. A container Podman marks `unhealthy` has had `failureThreshold` checks in a row that failed or
did not finish within `timeoutSeconds`; it is a mark and no more: the app keeps running, the unit stays active, and nothing
restarts. Podman says a check that could not finish with its own exit status, 125 (`healthcheck command exceeded timeout`;
also a container that is not running), and keeps `ExitCode: -1` in the health log (`podman inspect <container> --format
'{{json .State.Health.Log}}'`), against the check's own status for one that ran. A slow node makes the first kind: the
check runs past its timeout, so a probe that does real work fails when the node is slow, and with `Never` that only marks.
After a start the mark is of no use to monkeydo, which judged the app at READY.

Podman does not document the annotation. Its man pages (`podman-kube-play(1)` and `podman-systemd.unit(5)`, on docs.podman.io
for the newest version and in the repository's `docs/source/markdown` at v5.4.2 and at main, and the man pages installed
with 5.4.2) have no mention of `io.containers.sdnotify`. The nearest documented form is the `Notify=healthy` key of a
`.container` file in `podman-systemd.unit(5)`, and a `[Kube]` section has no such key. The source is the reference:
`sdNotifyAnnotation` in `pkg/domain/infra/abi/play.go` and `getSdNotifyMode` in `pkg/domain/infra/abi/play_utils.go`
(podman 5.4.2). So the guard is a test, `TestRealPodGate`, which runs a real pod under rootless Podman and the user's
systemd (`just check-podman`). It needs both, so crate's check container skips it: run it by hand when Podman is upgraded.

What the gate does, by what the pod says:

- A start whose probe never passes fails at the unit's `TimeoutStartSec`, since with `Never` nothing else ends it
  (measured: a start with a 40-second timeout ended at about 50 seconds, the stop included). The start of a pod whose
  `restartPolicy` is `Always` or `OnFailure` ends sooner, because Podman restarts the unhealthy container and the unit's
  start fails when its container stops before READY, but that is the risk above, and the lane says so.
- The reason of a gated unit that did not start is `<unit> did not become ready: its readiness probe did not pass within
  <time>`, then the app's last lines from the unit's journal since the restart: the lines that say an error (error,
  fatal, panic, exception, cannot, refused, denied, and the like), else the last lines, at most 4 lines and 220
  characters, with systemd's and Podman's own lines left out. The whole reason keeps the contract's 500 characters. A
  start that fails for another reason (an image that does not pull) is `<unit> failed to start (<what systemd said>)`,
  with the same lines. `failed_check` is `containers:<file>` as before, and the app's line names its app and version.
- A change of a `.kube`'s YAML (a new release of the app) restarts its unit, and puts the YAML back when the unit does
  not become ready. Whatever moved for a unit in one tick restarts it once (below).

How long a start may take. A probe takes `initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)` to
fail (Podman's start period, retries, interval and timeout, with Kubernetes's defaults of 10s, 3 and 1s where a field is
not set). The start must outlast that, or systemd ends it first and the reason is a timeout, not the app's. The rule, for
each gated pod:

- the start needs that time and 30 seconds more (the image pull and the pod's creation are in the start). With `Never`
  nothing but `TimeoutStartSec` ends a start whose probe never passes, so the lane sets it for every gated pod, not only a
  slow one, in a drop-in of its own, `<file>.kube.d/00-monkeydo-readiness.conf`. It sorts first, so a drop-in of git's comes
  after it;
- the same drop-in has the restarts: `Restart=always`, `RestartSec=5`, and `StartLimitBurst=5` in `StartLimitIntervalSec=600`.
  A pod that stops (its process crashes, it is killed) comes back, and one that cannot stay up ends failed after 5 starts in
  10 minutes, where the alert on a failed unit sees it. They are written for every `.kube` whose pod has `restartPolicy:
  Never`, gated or not, since Podman restarts nothing of it and a crash would leave it down; and for a gated pod of any
  policy, whose unit ends inactive when Podman takes the container down. A pod with `Always` or `OnFailure` and no gate keeps
  Podman's own restart, and gets none of these. For each key git sets, git's stands, and the lane writes only the rest; if
  git sets `Restart=`, the restarts are git's whole;
- a `TimeoutStartSec=` of git's stands, whatever it is. When it is shorter than the pod needs, the tick says so, by app
  and with both times, as one more of the lines below (systemd can end that start by its timeout, and the reason is then
  the timeout's). `infinity` is given what the probe needs;
- the restart command is given the unit's start timeout and 45 seconds, in place of the node's 60 seconds: a start that
  ends at its timeout is then stopped, which takes the containers' grace and more, and the unit's verdict comes before any
  limit of monkeydo's. The `restart` verb takes the same limit;
- the settle window (10 seconds) starts after the restart returns, when the pod is already healthy, so it needs no change.

A unit is restarted once in a tick, after all its files are written: its Quadlet file, its drop-ins (the lane's own readiness
drop-in among them) and the YAML it plays. Each start of a gated app waits for its probe, so a restart for each file would
double the time of a tick that touches several apps. If the unit does not settle, every file of it is put back as it was and
the unit restarts on them: one failure, named by the unit's Quadlet file, with the reason and the event as before. A build a
container uses is its own unit's change, and is put back with the container.

The tick has the time `dazoo-sync.service` gives it (300 seconds, read from the checkout as for the probe rule), less 30
seconds for the rest of the tick. Before it writes a unit's files, the lane asks whether the unit may start in what is left:
a gated pod may need its start timeout and the stop that follows a start that ends at it, any other unit about 30 seconds. A
unit that may not fit is left, files and all, for the next tick, which finds it as it was. The tick is no failure for it:

```
monkeydo: containers: /etc/containers/systemd/board.kube: left for the next tick: board.service may need 2m33s to start and the tick has 1m12s left
```

Its total line is a pass whose `reason` says what it left (`2 changes left for the next tick, for want of time (the tick's
limit): a.kube, b.kube`), `tick.json` has them in `left`, and the next tick deploys them. The first unit of a tick always runs: a
unit that alone needs more than the tick has is the probe rule's to warn of, and never deploying it would be worse.

A tick runs its lanes one after the other, under one lock. So a start that takes the probe's whole time (hearsay-bay's is
1930 seconds, 32 minutes) keeps the lanes after it on that node waiting, and the node's next tick says `another tick is
running`. Another node's tick is its own, and no other node waits. Only a pod that cannot serve takes that long: a pod that
serves is READY at its first passing check. The node's timer for the tick must allow the longest start of an app the node
runs (dazoo's `dazoo-sync.service` ends the tick at 300 seconds).

The tick limit. All of this runs inside one tick, which systemd ends at the `TimeoutStartSec` of dazoo's
`dazoo-sync.service` (300 seconds), in the middle of a deploy. So a gated pod's probe must fail within that limit, less
a headroom of 90 seconds: the start's own 30-second margin (the image pull and the pod's creation), and 60 seconds for
the rest of the tick (the fetch of git, up to 15 seconds, the other lanes, and each change's 10-second settle window). With
today's limit that is 210 seconds of `initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)`. The lane
reads the limit from the unit's file in the checkout (`nodes/mutable/_sync/dazoo-sync.service`), so the rule and the
unit cannot drift; a checkout without that file is held to 300 seconds. For a pod that is gated and whose probe takes
longer, the tick says, by app and with its fail time:

```
monkeydo: containers: warning: <app>: its probe takes <fail> to fail (initialDelaySeconds + failureThreshold x (periodSeconds + timeoutSeconds)), longer than the tick can wait, <limit less headroom> (dazoo-sync.service TimeoutStartSec=<limit>, less 90s); a deploy that cannot serve ends the tick, not the probe
```

It is one more of the lines behind `refuseUngated`. (A start that is allowed more time, by the drop-in above, still ends the
tick when it runs past the limit: the drop-in keeps the unit's verdict ahead of a timeout of the unit's, and this line
says the tick's own is nearer.)

Each tick also says, for every `.kube` the lane renders, what the gate lacks, one line each, in the tick's log:

```
monkeydo: containers: warning: <app>: no readiness gate; a deploy that cannot serve reads pass
monkeydo: containers: warning: <app>: volume <name> at <path> has no :U; a new uid range loses write access
```

The first is for a pod with no `livenessProbe` in some container, or with no `io.containers.sdnotify: healthy` annotation.
A third line is for a gated pod whose own `TimeoutStartSec=` is shorter than its probe needs. A fourth is for a pod with a
probe whose `restartPolicy` is not `Never` (or has none):

```
monkeydo: containers: warning: <app>: restartPolicy is Always, not Never: podman restarts a container whose probe fails, so a slow spell kills the app
```

The second is for a pod under `UserNS=auto` (in its file or a drop-in) that mounts a `persistentVolumeClaim` whose
`mountPath` has no `:U`: Podman gives a volume to a new uid range only while it is empty, so the next range cannot write
the data. `monkeydo check` prints the same lines. One constant, `refuseUngated` in `cmd/monkeydo/main.go` (off), turns every
line into a refusal: the scope changes nothing until git has every gate, every `Never`, every `:U`, every start timeout and every probe that fits the tick.

### Units that should run, and a stop on purpose

An alert on a unit that failed sees only what systemd calls failed. A unit that stops cleanly ends inactive (exit 0) and stays
so, and a unit that is not on the node is never seen at all. So each tick says which units should be running, and an alert
asks which of them are not.

Each tick, after its lanes, writes `monkeydo_units.prom` in Alloy's textfile folder (`/var/lib/alloy/textfile`, under
`--root`; `--textfile PATH` or `none` to change it):

```
monkeydo_unit_expected{scope="root",unit="board.service"} 1
monkeydo_unit_expected{scope="root",unit="old.service",reason="moved to the new host"} 0
monkeydo_unit_state{scope="loke",unit="loke.service",state="active"} 1
```

- `monkeydo_unit_expected` is 1 for each unit the lanes keep that should be active: each `.container` and `.kube` the
  containers lane renders (the system's, and each account's, apps included) and each unit the units lane lists, less what is
  normally inactive. What is normally inactive is read from the unit as systemd has it, never from a list: a `Type=oneshot`
  service that does not stay active (`RemainAfterExit=no`), and a service that a timer, a path or a socket starts
  (`TriggeredBy`). A job (a Quadlet oneshot) is the same. A unit in git that systemd has not loaded is still expected, and
  its state says `not-found`: it is the unit that is missing. A unit that left git has no series.
- `monkeydo_unit_state` is each of those units' `ActiveState` in its own systemd, as monkeydo read it at the tick. It exists
  because node_exporter's systemd collector reads only the system's systemd, and only names its filter lets through
  (`[a-z][a-z0-9@_.-]{0,40}` and a unit suffix): an account's units (loke's, in `user@1001`) are not in `node_systemd_unit_state`
  at all. For the system's units the alert reads node_exporter's own state, which is live; monkeydo's is as old as the tick.

A stop on purpose is declared in git, in the node's `units` file, beside the units that run:

```
stop <unit> <reason>
stop <account>/<unit> <reason>
```

The reason is required, in plain words. It is on the metric (cut to 60 characters), so a dashboard shows the stop with its
reason, and nothing is only silenced in Grafana. A declared stop is any unit of the system's systemd, a Quadlet's as well as
a listed one, or of an account's with the account before a slash. The units lane stops it when it runs, at every tick, and the
containers lane writes its file when git changes it and never restarts or starts it. A unit cannot be both listed to run and
declared stopped. When a `stop` line leaves git the units lane starts the unit once, since git no longer says it is stopped; an
account that is not on the node yet holds its stop at a later tick.

monkeydo does not start a unit that is inactive and not declared stopped: starting is the operator's act (`monkeydo restart`,
after the operator says yes). `Restart=always` covers a crash: a gated pod gets it from the lane (above), and a unit that
still stays down is an alert, which is what the metric is for.

### The self-test

Crate's check cannot run the real-pod tests, and the Podman that matters is each node's own. So each node runs the same
cases nightly, `monkeydo selftest`, from a timer in dazoo (`monkeydo-selftest.timer`, 04:30). It plays throwaway pods in the
rootless Podman of an account (`selftest`) that has nothing else of Quadlets, through the lane as a tick runs it for an
account, so it never touches the system's folder, which the tick's lane keeps whole, nor any app: its pods and units are
named `mdst<pid>`, and all of it is removed at the end (the lane removes the units and files as for an account that leaves
git, then `podman pod rm -f`). It takes no lock of the tick's, so a tick runs beside it. The cases:

- `gate-passes`: a pod with the annotation, `restartPolicy: Never` and a probe that passes: the restart returns healthy,
  and the tick holds;
- `gate-fails-rolls-back`: a probe that never passes: the start ends at its `TimeoutStartSec`, the change fails at the
  healthy step, the reason says the readiness probe and the app's own line, the YAML is put back, and the deploy is a fail;
- `ungated-reads-pass-with-warning`: a pod with no annotation and a failing probe reads pass, and the lane says so;
- `gate-recovers`: a passing probe again holds;
- `probe-fails-after-ready-keeps-the-app`: after READY the probe fails far more often than `failureThreshold`, and then
  cannot run at all (it passes its timeout, Podman's exit 125, `ExitCode -1` in the health log): the app keeps running, the
  unit stays active and does not restart, and the container is `unhealthy`;
- `crash-after-ready-comes-back-by-systemd`: the container is killed after READY, and the pod comes back through the
  unit's `Restart=always`, healthy, within the start limit;
- `ungated-never-pod-comes-back-by-systemd`: a pod with no probe and no annotation, `restartPolicy: Never`, whose container
  is killed: the unit comes back through the restarts the lane gave it, and the app runs;
- `restart-always-kills-the-app`: what the gate replaces. The same pod with `restartPolicy: Always`, and git's
  `Restart=no` so the unit is as an app's was, and a probe that fails after READY: Podman restarts the container, the pod
  goes down and the unit ends inactive. The lane says why that is a risk. If a Podman no longer does this, the case fails,
  and the design is to be looked at again;
- `slow-start-gets-timeout-drop-in`: an app that is ready at 95 seconds, past systemd's 90, is given its `TimeoutStartSec`
  drop-in and holds;
- `cleanup`: nothing of the test is left in the account.

A run takes about 8 minutes. It prints each case, and with `--textfile` writes Alloy's textfile metrics, each with the Podman
version as a label: `monkeydo_selftest_ok` (1 when every case passed), `monkeydo_selftest_last_success_timestamp_seconds`
(kept from the file before when a run fails) and `monkeydo_selftest_case_ok{case=...}`. A case that fails is a finding, not
a failed run: the exit status is 1, and the timer's service takes 1 as success, so the metric is the finding. A self-test that
cannot begin (the account has other Quadlets, the image does not pull) is the case `setup`. The same cases are the repository's
`TestRealPodGate` (`just check-podman`).

Secret values are passed on stdin only, never in arguments or logs. In an account's home, monkeydo reads and writes only
as that account.

## Usage

```
monkeydo run   --checkout DIR --node mutable/<name> [--lanes accounts,files,packages,releases,secrets,containers,units] [--textfile PATH|none]
monkeydo check --checkout DIR --node mutable/<name> [--quadlet GENERATOR] [--releases OCI-LAYOUT]
monkeydo pins  --checkout DIR --node mutable/<name>
monkeydo status [<scope>] [--json]
monkeydo ps     <scope> [--json]
monkeydo logs   <scope> <unit> | --container <name>  [--lines N] [--since T] [--json]
monkeydo restart <scope> <unit> [--json]
monkeydo rm     <scope> <name>... [--json]
monkeydo selftest [--account selftest] [--textfile PATH]
monkeydo version
monkeydo help
```

`monkeydo help` is the one list of the verbs and their flags.

- `run` applies the lanes to the host. Use `--root` and `--state` to point it at another root and record folder.
- `check` proves a declaration without a host, for CI, from the commit alone: its verdict never depends on the machine
  it runs on, and it holds no credential. It renders each scope, the system's and every account's, as the lane would
  on a scratch root that the commit makes: each app's release installed from `--releases`, an OCI image layout of the
  releases fetched before the check, each blob proved by its pinned digest; and a passwd with each account git keeps.
  With `--quadlet`, it also validates every Quadlet render with that generator.
- `status`, `ps` and `logs` show what runs on the node now, and change nothing. A scope is `root` (the system's
  systemd and root's podman) or an account with Quadlets in git. Each reads the node's own checkout
  (`/var/lib/dazoo/repo`), its name (`/etc/dazoo/sync.env`) and its state (`/var/lib/monkeydo`), and no verb takes a
  path, so they run as root for a caller who is not (sudo). Every scope, unit and container a caller names must be one
  monkeydo knows: a unit git declares for the scope or the last tick installed, a container of the scope's podman.
  `status` gives each unit as declared and installed: one declared and not installed is one the last tick could not
  install, and `status <scope>` gives that tick's step and reason (`tick.json`). With `--json`, each prints one JSON
  object of monkeydo's own shape; an error is `{"outcome", "reason"}`, and its exit status 1.
- `restart` and `rm` act, and undo themselves: a restart is judged as a tick judges a change (active after the window,
  never failed, no restart of its own), and rm removes only a stopped container or pod that a unit of the scope made,
  which its unit makes again at its next start. Each takes monkeydo's lock with no wait, so it never runs beside a tick
  (`not_finished`). What changes what runs is a commit to git, never a verb.
- `pins` prints what a check of the node renders from, one app release a line: its registry ref or URL, and its
  digest. It reads git alone, so the fetch that fills `--releases` runs outside the check, with its own login.

| Exit status | Meaning |
| --- | --- |
| 0 | The host matches git |
| 1 | A lane refused its input, or a change failed and was rolled back. The log names it |
| 2 | monkeydo could not run (usage, another run holding the lock, or the record) |

## Development

```
just check                  # scripts/check.sh: gofmt, go vet, go test. crate's merge queue runs the same
just build                  # the binary, in dist/monkeydo/bin
```

A change lands through crate's merge queue on the server (`git land`). Each move of main whose commits ask one
(Conventional Commits) is tagged `v<x.y.z>` by crate, which builds the binary at that version (`Containerfile`) and
publishes it as an OCI artifact, `ghcr.io/matta-kelly/monkeydo:<x.y.z>`, and prints its pin line, the pin a node takes
in dazoo.

`just check-podman` runs the real-pod tests, the self-test's cases (about 8 minutes). They need rootless Podman and the user's systemd, write the
user's `~/.config/containers/systemd`, and refuse to run where another Quadlet is.

The YAML of a `.kube` is read with `go.yaml.in/yaml/v3`, vendored in `vendor/`, so the build and the check reach no network.

Code layout: `engine/` (the run and its record), `lanes/` (one package per lane), `units/` (restart and health checks
for systemd units), `node/` (the only code that touches the host), `cmd/monkeydo/` (the command).

## Status

Not built yet: commands for immutable images.
