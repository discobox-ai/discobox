package agentlayer

import (
	"embed"
	"slices"
)

// unitFiles are the agent's own units: what boots a box before any feature
// is provisioned, so they cannot be a feature's. They run the agent from
// AgentPath.
//
//go:embed units/*
var unitFiles embed.FS

// Unit is one of the agent's units: its file, where it is installed, and
// the target that pulls it in, the way its [Install] section says.
type Unit struct {
	Name string
	Path string
	// target pulls the unit in: a link in its .wants directory, or its
	// .requires directory when required. Empty is a unit something else
	// starts.
	target   string
	required bool
}

// Link is where the link that pulls the unit in is, and false for a unit
// something else starts.
func (u Unit) Link() (string, bool) {
	if u.target == "" {
		return "", false
	}
	return u.linkDir() + "/" + u.Name, true
}

// AgentStartUnit is the unit that starts the agent once its bootstrap is in
// place.
const AgentStartUnit = "discobox-sandbox-agent.path"

// AgentServiceUnit is the agent's own service, which AgentStartUnit starts.
const AgentServiceUnit = "discobox-sandbox-agent.service"

// ProxyBridgeUnit is the sandbox's egress bridge, which also runs its DNS
// stub.
const ProxyBridgeUnit = "discobox-proxy-bridge.service"

func (u Unit) linkDir() string {
	kind := ".wants"
	if u.required {
		kind = ".requires"
	}
	return "/etc/systemd/system/" + u.target + kind
}

// Units are every unit the agent boots a box with. A unit file's [Install]
// section and its entry here say the same thing: the entry is what lays the
// link where no systemctl runs, as in a container that has not started.
var Units = []Unit{
	{Name: "discobox-docker-configuration.service", Path: "/etc/systemd/system/discobox-docker-configuration.service"},
	{Name: "docker-configuration.conf", Path: "/etc/systemd/system/docker.service.d/discobox-configuration.conf"},
	{Name: "docker-configuration.conf", Path: "/etc/systemd/system/containerd.service.d/discobox-configuration.conf"},
	{Name: "discobox-wire.service", Path: "/etc/systemd/system/discobox-wire.service", target: "sysinit.target", required: true},
	{Name: AgentServiceUnit, Path: "/etc/systemd/system/" + AgentServiceUnit},
	{Name: "discobox-sandbox-agent.path", Path: "/etc/systemd/system/discobox-sandbox-agent.path", target: "paths.target"},
	{Name: ProxyBridgeUnit, Path: "/etc/systemd/system/" + ProxyBridgeUnit, target: "multi-user.target"},
	{Name: "discobox-trust-ca.service", Path: "/etc/systemd/system/discobox-trust-ca.service", target: "sysinit.target"},
	{Name: "discobox-render-proxy-env.service", Path: "/etc/systemd/system/discobox-render-proxy-env.service", target: "sysinit.target"},
	{Name: "journald-console.conf", Path: "/etc/systemd/journald.conf.d/discobox-console.conf"},
	{Name: AgentSliceUnit, Path: "/etc/systemd/system/" + AgentSliceUnit},
	{Name: "discobox-terminals.slice", Path: "/etc/systemd/system/discobox-terminals.slice"},
	{Name: "agent-slice.conf", Path: "/etc/systemd/system/dbus.service.d/discobox-agent-slice.conf"},
	{Name: "agent-slice.conf", Path: "/etc/systemd/system/systemd-journald.service.d/discobox-agent-slice.conf"},
}

// AgentSliceUnit is the slice the agent's control path runs in, outside the
// box's capped workload (ADR 26-12-12-200 §2).
const AgentSliceUnit = "discobox.slice"

// MachineUnits are what a machine sandbox boots with: Units; the drop-in
// that runs discobox-wire.service where its pool placed the bootstrap rather
// than where a container's config volume is, powering the machine off when
// the wiring fails (ADR 26-11-02-023 §3); and the unit apply starts to wire
// the running machine in place (WireInPlaceUnit, ADR 26-11-23-458 §2).
var MachineUnits = append(slices.Clip(Units),
	Unit{Name: "discobox-wire-machine.conf", Path: "/etc/systemd/system/discobox-wire.service.d/discobox-machine.conf"},
	Unit{Name: WireInPlaceUnit, Path: WireInPlacePath},
)

// WireInPlaceUnit is the unit `discobox-provision apply` starts on a running
// machine sandbox to mount its volumes and sources in place, rather than
// have the machine restarted for its boot to mount them (ADR 26-11-23-458
// §2). Only a machine is placed it.
const WireInPlaceUnit = "discobox-wire-in-place.service"

// WireInPlacePath is where a machine's pool places WireInPlaceUnit: apply
// wires in place where it finds it.
const WireInPlacePath = "/etc/systemd/system/" + WireInPlaceUnit

// LaunchdUnits are the agent's units on a macOS guest: one launch daemon,
// which launchd loads at boot from where it lies, so nothing links it. It
// starts the agent at boot, and the agent waits for its bootstrap itself (ADR
// 26-10-09-143 §1). None of Units has a macOS counterpart: the volumes are not
// wired, and nested Docker, the desktop and the trust and proxy units' Linux
// mechanisms are absent there (ADR 0145 §7).
var LaunchdUnits = []Unit{
	{Name: LaunchdAgentLabel + ".plist", Path: "/Library/LaunchDaemons/" + LaunchdAgentLabel + ".plist"},
}

// LaunchdAgentLabel is the agent's launch daemon's label, which launchctl
// names it by.
const LaunchdAgentLabel = "ai.discobox.sandbox-agent"
