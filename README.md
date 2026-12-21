# couch

Sandboxes for agents, hosted on your rooted LG TV. One region: your living room.

couch turns a rooted LG webOS TV into a small sandbox host. You create sandboxes from your laptop, your agent runs code in them, and the TV shows them as cushions on a sofa while they work.

```
$ couch new
sandbox popcorn ready in 18ms · 128 MB ram · 64 MB disk · region living-room
$ couch exec popcorn -- python3 -c "print('hello from a 2016 tv')"
hello from a 2016 tv
$ couch fork popcorn
forked popcorn → popcorn-2 in 26ms
```

Each sandbox is a small Alpine Linux with Python 3. You can fork a sandbox, take snapshots, and stop a sandbox to save it to the TV's storage, then resume it later.

## What you need

- An LG webOS TV that is rooted and has [Homebrew Channel](https://github.com/webosbrew/webos-homebrew-channel) installed, which gives you root SSH. See [webosbrew.org/rooting](https://www.webosbrew.org/rooting/) for how to root.
- About 80 MB of free storage on the TV.
- A Mac, Linux or Windows computer on the same network.

## Install

**On the TV**, over root SSH:

```sh
ssh root@<tv-ip>
curl -fsSL https://raw.githubusercontent.com/mdmohsin7/couch/main/install.sh | sh
```

The installer:

1. Checks the TV.
2. Downloads Alpine Linux and verifies its checksum.
3. Installs Python into a shared base image (about 50 MB).
4. Creates a random access token.
5. Installs the dashboard app.
6. Starts couch, and sets it to start again when the TV boots.

To skip the dashboard app, set `COUCH_DASHBOARD=0`. To skip starting at boot, set `COUCH_AUTOSTART=0`.

**On your computer:**

```sh
curl -fsSL https://raw.githubusercontent.com/mdmohsin7/couch/main/install-cli.sh | sh
couch connect <tv-ip>        # reads the token over SSH, once
couch new
```

## Commands

| Command | What it does |
|---|---|
| `couch new [--name N] [--from SNAPSHOT\|BOX]` | create a sandbox (about 20 ms) |
| `couch exec <box> -- CMD` | run a command and stream its output (`--detach` for servers) |
| `couch sh <box>` | a simple line-by-line shell |
| `couch cp ./file box:/workspace/` | copy files in or out |
| `couch apk <box> add git jq` | install Alpine packages into one box (also `del`, `search`, `info`) |
| `couch host <box> 8000` | address of a server running in a box, reachable on your network |
| `couch fork <box>` | copy a box's files into a new box |
| `couch snapshot <box> <name>` | save a named snapshot on the TV |
| `couch stop <box>` / `couch resume <box>` | save a box to storage and free its RAM, then bring it back |
| `couch pause <box>` / `couch unpause <box>` | freeze and thaw every process in a box |
| `couch ls`, `couch info`, `couch rm` | list, inspect, delete |
| `couch status` | the TV's CPU, memory and storage |
| `couch connect`, `couch regions` | pair more TVs; each TV is its own region (`--region`) |

Python packages install into a virtual environment: `python3 -m venv .venv && .venv/bin/pip install requests`.

### Installing packages

Sandboxes have no root, so `apk add` inside one fails. Use `couch apk` instead:

```sh
couch apk api add git jq
couch exec api -- git --version
```

couchd runs Alpine's `apk` for that one sandbox: as root, but chrooted into the sandbox, so the packages go into the sandbox's own writable layer and count against its disk cap (64 MB by default, `--disk` up to 128). Forks, snapshots and `stop`/`resume` keep them. To keep this safe:

- only package names are accepted: no local `.apk` files and no flags, so everything comes signed from Alpine's repositories;
- package install scripts don't run (`--no-scripts`). Most command-line tools don't need them;
- the sandbox is frozen while `apk` runs, and `apk` runs inside the sandbox's memory and CPU limits.

Package installs need overlayfs, so they don't work on TVs where couch falls back to bind mode.

**Old kernels.** TV kernels older than 3.17 (this one is 3.10) have no `getrandom` system call, and newer Alpine programs such as `git` fail without it. On those TVs couchd preloads a 2 KB shim into sandboxes that falls back to `/dev/urandom` (source in `compat/`, built with `compat/build.sh`, which needs zig). Statically linked programs can't use the shim.

## Using it with an agent

Give your agent the CLI. For example, with Claude Code:

```sh
claude --allowedTools "Bash(couch:*)" \
  "Use the couch CLI (couch --help) to spin up 3 sandboxes and benchmark three ways to count primes, one per sandbox. Then delete them."
```

## How it works, and what it is not

couch is **not a VM**. TV chips have no hardware virtualisation, and TV kernels usually lack most container features. Each sandbox is built from what TV kernels do have:

- **Filesystem:** a read-only Alpine base shared by every sandbox, with the sandbox's own changes on top in a capped RAM disk. It uses overlayfs where the TV has it, and read-only bind mounts where it doesn't.
- **Isolation:** `chroot`, plus a separate unprivileged user for every sandbox.
- **Limits:** cgroups for memory, CPU share and freezing; process-count limits stop fork bombs.

That means:

- **Sandboxes share the TV's network.** Code in a sandbox can reach your home network and the internet.
- **Sandboxes can see the TV's process list** through `/proc`. They can't touch other processes, because each sandbox runs as its own user.
- **No root inside a sandbox.** `apk add` inside a sandbox fails; `couch apk` installs packages for it (see above).
- **Running sandboxes live in RAM.** When the TV turns off, a running sandbox goes back to its last `couch stop`, or is gone if it was never stopped.

Use it for your own agents and your own code. **Don't run code from strangers on it, and don't expose port 7070 to the internet.** The token is the only thing protecting it.

## Tested on

- **LG 32LH604T (2016, webOS 3):** kernel 3.10, 2 Cortex-A9 cores, 677 MB RAM. Overlay mode works, and Python 3.14 runs fine.

From community kernel configs, other generations should work too: every webOS TV runs 32-bit ARM programs, and the cgroups couch needs are common. TVs without overlayfs (webOS 1–2, some 2016 models) fall back to bind mode, where forks are slower. If you try another model, please open an issue with `couch status` output.

## Uninstall

On the TV: `/home/root/couch/couch.sh uninstall`. This stops everything, removes the sandboxes, the dashboard app and the boot script, and deletes the install folder.

## License

MIT
