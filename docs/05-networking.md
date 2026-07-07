# 05 - Networking

> **Status: mostly TODO.** Today minidock gives each container an *isolated* network
> namespace and brings up `lo` (loopback) inside it — that's it. There is no bridge,
> no veth, no internet access. This document explains exactly what you have now, then
> walks you through building real bridge networking step by step. It is both a
> deep-dive and a build guide.

A quick reminder before we start: container creation needs Linux and root. On Windows,
build and explore the code, but **run real containers in WSL2 with `sudo`**. See the
[README](../README.md) for the golden path.

---

## 1. What a network namespace actually does

A **network namespace** ("netns") is a kernel-isolated copy of the entire network
stack: its own network interfaces, routing table, ARP table, firewall (iptables)
rules, and `/proc/net`. A process inside one netns cannot see or touch the interfaces
of another netns. This is what lets two containers both bind port 80 without
colliding — each has its own private port space.

minidock asks for a fresh, empty netns by including `CLONE_NEWNET` in the clone flags
when it re-executes itself as the container's PID 1. From
[`internal/container/run_linux.go`](../internal/container/run_linux.go):

```go
cmd.SysProcAttr = &syscall.SysProcAttr{
    Cloneflags: syscall.CLONE_NEWUTS |
        syscall.CLONE_NEWPID |
        syscall.CLONE_NEWNS |
        syscall.CLONE_NEWIPC |
        syscall.CLONE_NEWNET, // <-- new, empty network namespace
    Unshareflags: syscall.CLONE_NEWNS,
}
```

(For how the other flags work, see [namespaces](01-namespaces.md). For the re-exec /
fd-3 sync-pipe dance, see [the process model doc](00-overview.md) and the inline
comments in `run_linux.go`.)

The key word is **empty**. A brand-new netns has exactly one interface — `lo`, the
loopback device — and even that starts in the `DOWN` state. No `eth0`, no route to
the outside world, nothing.

---

## 2. What minidock does today: just loopback

The only thing minidock currently does inside that empty netns is bring `lo` up.
That happens in the child, just before `pivotInto`, via
[`internal/network/network_linux.go`](../internal/network/network_linux.go):

```go
// SetupLoopback brings the "lo" interface up inside the container's netns.
// Best-effort: errors are non-fatal.
network.SetupLoopback()
```

Under the hood `SetupLoopback()` shells out to the `ip` tool (roughly `ip link set lo
up`) and ignores failures — it's "best effort" so a container without `ip` installed
still boots. The whole of `network_linux.go` is small on purpose, and the file itself
carries a big TODO describing the bridge/veth/NAT work this document is about. There is
a matching `//go:build !linux` stub so the package still compiles on Windows.

So what can a container do today?

```sh
# inside the container (WSL2):
ping 127.0.0.1      # works — loopback is up
ping 8.8.8.8        # FAILS — no route, no external interface
```

You can talk to *yourself*. You cannot talk to the host, to other containers, or to
the internet. To fix that, we build a bridge.

---

## 3. The plan: a host bridge + a veth pair per container

Real container runtimes (Docker's default `bridge` driver, for example) wire each
container up like this:

- A single **Linux bridge** on the host — a virtual switch. minidock will call it
  `minidock0` and give it a gateway IP like `10.10.0.1/24`.
- For each container, a **veth pair**: two virtual interfaces joined like a pipe.
  Whatever goes in one end comes out the other. One end stays on the host and is
  plugged into the bridge; the other end is *moved into the container's netns* and
  becomes its `eth0`.
- The container gets an IP on the bridge subnet (e.g. `10.10.0.2/24`) and a default
  route pointing at the bridge's gateway IP.
- The host enables IP forwarding and adds an iptables **MASQUERADE** rule so traffic
  leaving the subnet gets NAT'd out the host's real interface — that's the internet.

### ASCII diagram

```
                          HOST netns
   +-----------------------------------------------------------+
   |                                                           |
   |   eth0 (real NIC, e.g. 192.168.1.50)                      |
   |     |                                                     |
   |     |  iptables MASQUERADE (NAT) + ip_forward=1           |
   |     |                                                     |
   |   +-----------------------------+                         |
   |   |   bridge: minidock0         |  10.10.0.1/24 (gateway) |
   |   +--------+----------+---------+                         |
   |            |          |                                   |
   |        veth-h-A    veth-h-B          (host ends of veth)  |
   +------------|----------|-----------------------------------+
                |          |
        ........|..........|....... netns boundary ............
                |          |
            veth-c-A    veth-c-B
            = eth0      = eth0
         10.10.0.2/24  10.10.0.3/24
   +-----------+    +-----------+
   | container |    | container |
   |     A     |    |     B     |
   |  lo (up)  |    |  lo (up)  |
   +-----------+    +-----------+
```

The bridge is the switch; each container hangs off it by a veth "cable". Containers on
the same bridge can reach each other directly (A pings B). Outbound packets to the wider
world hit the gateway, get forwarded by the host, and are NAT'd by MASQUERADE.

---

## 4. The build recipe (matching the TODO in `network_linux.go`)

Below is the full sequence as raw `ip`/`sysctl`/`iptables` commands so you can see and
test it by hand first. In §6 we translate it into Go. `<pid>` is the container's PID —
in `run_linux.go` you already have it after `cmd.Start()` (the parent saves it into
state as `Pid`). `<id>` is the container id; use a short slice of it to name interfaces,
because Linux interface names max out at 15 characters.

### Step 0 — create the host bridge (once per host)

Do this the first time minidock needs networking; skip if `minidock0` already exists.

```sh
sudo ip link add minidock0 type bridge
sudo ip addr add 10.10.0.1/24 dev minidock0
sudo ip link set minidock0 up
```

### Step 1 — enable forwarding + NAT (once per host)

```sh
# let the kernel route between interfaces
sudo sysctl -w net.ipv4.ip_forward=1

# NAT anything from our subnet that is heading out a non-bridge interface
sudo iptables -t nat -A POSTROUTING -s 10.10.0.0/24 ! -o minidock0 -j MASQUERADE

# (defensive) allow forwarding to/from the bridge
sudo iptables -A FORWARD -i minidock0 -j ACCEPT
sudo iptables -A FORWARD -o minidock0 -j ACCEPT
```

`MASQUERADE` rewrites the source address of outgoing packets to the host's IP so
replies can find their way back — this is the "share the host's internet" trick.

### Step 2 — create a veth pair for this container

```sh
# names must be <= 15 chars; derive from the short container id, e.g. "ab12cd34"
sudo ip link add veth-h-ab12 type veth peer name veth-c-ab12
```

`veth-h-ab12` is the host end, `veth-c-ab12` is the container end. They're two ports on
the same virtual cable.

### Step 3 — plug the host end into the bridge

```sh
sudo ip link set veth-h-ab12 master minidock0
sudo ip link set veth-h-ab12 up
```

### Step 4 — move the container end into the container's netns

This is the heart of the trick. You move an interface into another network namespace by
referencing that namespace **by the PID of a process living in it**:

```sh
sudo ip link set veth-c-ab12 netns <pid>
```

After this, the host can no longer see `veth-c-ab12` — it has crossed the netns
boundary and now lives inside the container.

### Step 5 — configure the interface *inside* the container's netns

`ip netns exec` is a clean way to run a command in another netns by PID-derived handle,
but a simpler approach that matches minidock's design is to do this configuration **from
the child process itself**, since the child already lives in the new netns (see §6).
The raw commands, conceptually, are:

```sh
# rename the moved interface to the conventional "eth0", bring it + lo up
ip link set veth-c-ab12 name eth0
ip link set eth0 up
ip link set lo up

# give it an address on the bridge subnet and a default route to the gateway
ip addr add 10.10.0.2/24 dev eth0
ip route add default via 10.10.0.1
```

Pick a unique host part (`.2`, `.3`, ...) per container. A real implementation needs a
tiny IP allocator (a counter, or a bitmap of used addresses) — that's part of the
exercise.

### Step 6 — prove it

```sh
# inside the container:
ip addr            # shows eth0 with 10.10.0.2, lo up
ping 10.10.0.1     # the host bridge gateway
ping 8.8.8.8       # the internet, via MASQUERADE
```

### Cleanup

When the container exits, its netns is destroyed and the container end of the veth
disappears automatically. The **host** end (`veth-h-ab12`) is also removed when its
peer goes away. The bridge and iptables rules persist for the next container — your
`rm` path (see [`internal/cli`](../internal/cli/commands.go)) is a good place to garbage
collect anything left over.

---

## 5. Where this code goes in minidock

The ordering matters because of the parent/child split in `run_linux.go`:

```
PARENT (host netns)                    CHILD (container netns)
-------------------                    ----------------------
cgroups.New + limits
os.Pipe() (fd 3 sync)
cmd.Start()  --------- fork ---------> blocks reading fd 3 (waiting)
have pid now
  ensure bridge (steps 0-1)
  create veth pair  (step 2)
  host end -> bridge (step 3)
  cont end -> netns <pid> (step 4)
close write end of pipe  -- "go!" -->  fd 3 hits EOF, unblocks
cmd.Wait()                             SetupLoopback (lo up)
                                       configure eth0 + route (step 5)
                                       pivotInto(rootfs); mount /proc
                                       syscall.Exec the user command (PID 1)
```

The parent owns steps 0–4 (it can see the host bridge and knows the child's PID). The
child owns step 5 (it lives in the netns where `eth0` now exists). The existing fd-3
sync pipe is perfect for this: the parent does its host-side wiring *before* closing the
pipe, so the child only starts configuring `eth0` once the parent has finished moving it
into the netns. You'll likely add a second small handshake (e.g. write the assigned IP
into the `MINIDOCK_SPEC` env or down the pipe) so the child knows which address to use.

---

## 6. `ip` shell-out vs. netlink (the "real" way)

There are two ways to do all of the above from Go.

**A. Shell out to `ip` / `iptables`.** This is what `SetupLoopback()` already does. It's
the easiest to read and the easiest to copy from this doc — every command above maps to
one `exec.Command("ip", ...)`. Downsides: you depend on the `ip` and `iptables` binaries
being installed, parsing/handling errors is clumsy, and it's slower (a process spawn per
command).

```go
// shell-out style (matches SetupLoopback's approach)
func run(args ...string) error {
    cmd := exec.Command(args[0], args[1:]...)
    cmd.Stderr = os.Stderr
    return cmd.Run()
}
// e.g. run("ip", "link", "add", "minidock0", "type", "bridge")
```

**B. Talk to the kernel directly via netlink.** The `ip` tool is just a friendly front
end over the kernel's **netlink** socket API. You can speak that protocol from Go with
[`github.com/vishvananda/netlink`](https://github.com/vishvananda/netlink), which gives
you typed functions instead of string-built commands:

```go
// netlink style (illustrative — would add a dependency)
br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "minidock0"}}
netlink.LinkAdd(br)
netlink.LinkSetUp(br)

veth := &netlink.Veth{
    LinkAttrs: netlink.LinkAttrs{Name: "veth-h-ab12"},
    PeerName:  "veth-c-ab12",
}
netlink.LinkAdd(veth)
netlink.LinkSetMaster(veth, br)

peer, _ := netlink.LinkByName("veth-c-ab12")
netlink.LinkSetNsPid(peer, pid) // move into container netns by PID
```

netlink is no-fork, returns real errors, and is what production runtimes use. The
trade-off for a *teaching* runtime is that it adds a third-party dependency and a layer
of abstraction over the syscalls. A nice middle path: start by shelling out to `ip`
(matches the rest of minidock, zero new deps, easy to trace), then port to netlink once
the shape is working.

---

## 7. Port publishing (`--publish host:container`)

Bridge networking gives a container outbound access, but its `10.10.0.x` address is
private — nothing on your LAN can reach it. To expose a container service (say it listens
on port 80) to the host's port 8080, you add a `--publish 8080:80` flag and translate it
into a **DNAT** (destination NAT) rule on the host:

```sh
# redirect host:8080 -> container 10.10.0.2:80
sudo iptables -t nat -A PREROUTING -p tcp --dport 8080 \
     -j DNAT --to-destination 10.10.0.2:80

# also catch traffic from the host itself (locally-generated packets skip PREROUTING)
sudo iptables -t nat -A OUTPUT -p tcp --dport 8080 \
     -j DNAT --to-destination 10.10.0.2:80
```

`PREROUTING` rewrites the destination of *incoming* packets before routing; the matching
`OUTPUT` rule handles connections that originate on the host (e.g. `curl localhost:8080`).
The reply path is handled automatically by conntrack once these rules exist. You would
parse `--publish` in [`cmdRun`](../internal/cli/commands.go) (the client's flag parsing;
`cli.go` only dispatches), carry the mapping on the [`Spec`](../internal/spec/spec.go) (a
new field like `Ports []PortMap`), and have the daemon install the rules right after the
veth is wired up, around its `container.Spawn` call.

Remember to remove the DNAT rules on `rm`/exit, or stale rules accumulate.

---

## Try it yourself

You can test the whole recipe *without writing any Go* first — run a `/bin/sh` container,
find its PID on the host (`ps -ef | grep minidock`, or read
`~/.minidock/containers/<id>/state.json`), then run steps 0–5 by hand from a host shell. When
`ping 8.8.8.8` succeeds inside the container, you've proven the design before coding it.

## Exercises

1. **Bridge + veth (the core).** Replace the body of the networking TODO in
   `network_linux.go` with: ensure `minidock0` exists, create a veth pair named from the
   short container id, attach the host end to the bridge, move the container end into the
   netns by PID, and configure `eth0` + default route in the child. Start by shelling out
   to `ip` to match `SetupLoopback`. Add a tiny IP allocator so each container gets a
   unique `10.10.0.x`. Verify `ping 8.8.8.8` works inside the container.

2. **`--publish host:container`.** Add the flag to `run` in `internal/cli`, add a `Ports`
   field to `Spec`, and install/remove the `PREROUTING`+`OUTPUT` DNAT rules. Test with a
   one-liner HTTP server inside the container and `curl localhost:<host>` outside.

3. **Container-to-container connectivity.** Launch two containers, confirm A can `ping` B
   by IP across the bridge. Then (stretch) give each container a hostname-to-IP entry by
   writing `/etc/hosts` in its rootfs so `ping b` works by name.

4. **Port to netlink (stretch).** Re-implement exercise 1 using
   `github.com/vishvananda/netlink` and compare the code with the shell-out version.

5. **Cleanup + GC (stretch).** On `rm`/exit, delete the host veth and any published-port
   iptables rules for that container. Decide who tears down `minidock0` (probably never —
   leave it as a host-level resource).

## Further reading

`network_namespaces(7)`, `veth(4)`, `ip-link(8)`, `ip-route(8)`, `iptables(8)` and
`iptables-extensions(8)` (for `MASQUERADE` and `DNAT`), `bridge(8)`. For how real
runtimes standardize all of this behind a plugin interface, read the
[CNI specification](https://github.com/containernetworking/cni/blob/main/SPEC.md).

See also: [namespaces](01-namespaces.md), [the OverlayFS rootfs doc](03-filesystem-and-images.md),
the project [TODO](../TODO.md), and the [ARCHITECTURE](../ARCHITECTURE.md) overview.
