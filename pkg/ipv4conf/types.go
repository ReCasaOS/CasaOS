// Package ipv4conf sets the IPv4 address of a wired card of the host (CasaOS#387): it finds which
// network manager holds the card (NetworkManager, netplan rendered by systemd-networkd, or ifupdown), writes the
// new setting with that manager's own files and commands, and runs it as a trial. Before anything is
// applied, the files the change touches are copied byte for byte into a journal on disk; if nobody keeps
// the new setting before the deadline, or the core or the machine restarts during the trial, the files
// are put back and the manager applies them again.
package ipv4conf

import (
	"net/http"
	"net/netip"
	"time"
)

// Managers of a card, as GET /v1/sys/network/ipv4 names them.
const (
	ManagerNetworkManager = "networkmanager"
	ManagerNetplan        = "netplan"
	ManagerIfupdown       = "ifupdown"
	ManagerNetworkd       = "networkd"
	ManagerNone           = "none"
	ManagerSeveral        = "several"
)

// Methods of a setting.
const (
	MethodDHCP   = "dhcp"
	MethodStatic = "static"
)

// Why a card cannot be changed from the dashboard (Iface.Reason).
const (
	ReasonUnknownManager     = "unknown_manager"
	ReasonSeveralManagers    = "several_managers"
	ReasonManagerUnsupported = "manager_unsupported"
	ReasonMultipleAddresses  = "multiple_addresses"
	ReasonExtraRoutes        = "extra_routes"
	ReasonGatewayOutside     = "gateway_outside"
	ReasonProfileNotBound    = "profile_not_bound"
	ReasonSeveralNetplanIDs  = "several_netplan_ids"
	ReasonNetplanNMProfile   = "netplan_nm_profile"
	ReasonTrialOpen          = "trial_open"
	// ifupdown
	ReasonIfupdownVariant     = "ifupdown_variant"      // ifupdown2 or ifupdown-ng
	ReasonInterfacesComplex   = "interfaces_complex"    // more in /etc/network/interfaces than the form can keep
	ReasonInterfacesCloudInit = "interfaces_cloud_init" // cloud-init may write the file again
	ReasonDNSTool             = "dns_tool"              // systemd-resolved or openresolv holds /etc/resolv.conf
)

// Ends of a trial (Last.Reason, Status.Reason).
const (
	EndTimeout     = "timeout"
	EndAsked       = "asked"
	EndApplyFailed = "apply_failed"
	EndRestart     = "restart"
	EndKept        = "kept"
)

// TrialSeconds is how long the owner has to keep a new setting (D5).
const TrialSeconds = 120

// Setting is an IPv4 setting of a card, in its canonical form.
type Setting struct {
	Method  string   `json:"method"`
	Address string   `json:"address,omitempty"`
	Prefix  int      `json:"prefix,omitempty"`
	Gateway string   `json:"gateway,omitempty"`
	DNS     []string `json:"dns,omitempty"`
}

// Iface is a wired card as the dashboard shows it.
type Iface struct {
	Name      string   `json:"name"`
	MAC       string   `json:"mac"`
	Default   bool     `json:"default"`
	Manager   string   `json:"manager"`
	CloudInit bool     `json:"cloud_init"`
	Method    string   `json:"method"`
	Address   string   `json:"address"`
	Prefix    int      `json:"prefix"`
	Gateway   string   `json:"gateway"`
	DNS       []string `json:"dns"`
	Editable  bool     `json:"editable"`
	Reason    string   `json:"reason"`
	CanDHCP   bool     `json:"can_dhcp"`

	// what the writers need, never sent
	netplanID string
	nm        *nmProfile
	ifup      *ifupCard
	ours      bool // netplan: our own file holds the static setting
}

// TrialView is the trial that is open, as GET shows it (never with its code).
type TrialView struct {
	ID          string    `json:"id"`
	Iface       string    `json:"iface"`
	Deadline    time.Time `json:"deadline"`
	SecondsLeft int       `json:"seconds_left"`
	Old         Setting   `json:"old"`
	New         Setting   `json:"new"`
}

// Started is the answer to an apply: the code is given once, here.
type Started struct {
	ID             string    `json:"id"`
	Code           string    `json:"code"`
	Deadline       time.Time `json:"deadline"`
	Seconds        int       `json:"seconds"`
	Iface          string    `json:"iface"`
	Old            Setting   `json:"old"`
	New            Setting   `json:"new"`
	AddressChecked bool      `json:"address_checked"`
}

// Status is what the confirm page reads.
type Status struct {
	State       string `json:"state"` // open, kept, reverted
	SecondsLeft int    `json:"seconds_left,omitempty"`
	Iface       string `json:"iface,omitempty"`
	OldAddress  string `json:"old_address,omitempty"`
	NewAddress  string `json:"new_address,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Last is how the last trial ended.
type Last struct {
	ID     string    `json:"id"`
	Iface  string    `json:"iface"`
	State  string    `json:"state"` // kept, reverted
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
	Old    Setting   `json:"old"`
	New    Setting   `json:"new"`
	Error  string    `json:"error,omitempty"`
	// the fingerprint of the trial's code: the confirm page may still ask how it ended
	CodeHash string `json:"code_hash"`
}

// Refusal is an answer that is not a success: its HTTP status and its code (data.error_code).
type Refusal struct {
	Status  int    `json:"-"`
	Code    string `json:"error_code"`
	Field   string `json:"field,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Network string `json:"network,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

func (r *Refusal) Error() string {
	if r.Detail != "" {
		return r.Code + ": " + r.Detail
	}
	return r.Code
}

func badRequest(field string) *Refusal {
	return &Refusal{Status: http.StatusBadRequest, Code: "bad_request", Field: field}
}

func conflict(code string) *Refusal {
	return &Refusal{Status: http.StatusConflict, Code: code}
}

// errNoTrial is the one answer for no trial, a wrong id and a wrong code.
var errNoTrial = &Refusal{Status: http.StatusNotFound, Code: "no_trial"}

// errNotDue is a revert at the deadline of a trial whose deadline moved: the apply had only just ended.
var errNotDue = &Refusal{Status: http.StatusConflict, Code: "not_due"}

// static is a validated static setting.
type static struct {
	addr    netip.Addr
	prefix  netip.Prefix // the network, masked
	gateway netip.Addr
	dns     []netip.Addr
}

func (s static) setting() Setting {
	out := Setting{Method: MethodStatic, Address: s.addr.String(), Prefix: s.prefix.Bits(), Gateway: s.gateway.String()}
	for _, d := range s.dns {
		out.DNS = append(out.DNS, d.String())
	}
	return out
}
