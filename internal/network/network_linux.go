//go:build linux

// Package network handles the container's network namespace.
//
// Today this is the THINNEST part of minidock on purpose — it's your biggest
// build-it-yourself project. The engine creates an empty network namespace
// (CLONE_NEWNET), so a fresh container can see only its loopback interface, and
// even that starts DOWN. We bring loopback up here; everything else is a TODO.
//
// TODO(you): give containers real connectivity with bridge networking:
//
//	1. host:      ip link add minidock0 type bridge ; ip addr add 172.20.0.1/16 dev minidock0 ; ip link set minidock0 up
//	2. per box:   ip link add veth-h type veth peer name veth-c
//	3.            ip link set veth-c netns <container-pid>
//	4.            ip link set veth-h master minidock0 ; ip link set veth-h up
//	5. in netns:  ip addr add 172.20.0.2/16 dev veth-c ; ip link set veth-c up ; ip route add default via 172.20.0.1
//	6. host NAT:  iptables -t nat -A POSTROUTING -s 172.20.0.0/16 ! -o minidock0 -j MASQUERADE  (+ enable ip_forward)
//
// The full walkthrough (including doing it with raw netlink instead of the `ip`
// command) is in docs/05-networking.md.
package network

import "os/exec"

// SetupLoopback brings up "lo" inside the current network namespace. Call it
// from the container child after it has entered the new netns. Best-effort: a
// minimal rootfs may not even ship the `ip` tool.
func SetupLoopback() error {
	if _, err := exec.LookPath("ip"); err != nil {
		return nil // no `ip` available; skip quietly
	}
	return exec.Command("ip", "link", "set", "lo", "up").Run()
}
