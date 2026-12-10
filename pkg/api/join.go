package api

import "time"

// JoinKey is a key of the join service (unpackd join serve). Its secret is never stored, so it can't be shown again.
type JoinKey struct {
	ID string
	// Name is the machine name a node joining with the key gets. Empty means the node's hostname.
	Name string
	// Uses is how many different nodes may join with the key.
	Uses int
	// Expires is when new nodes can no longer join with the key.
	Expires time.Time
	// MachineIDs are the machines that joined with the key.
	MachineIDs []string
}

// MachineJoinKeys is one machine's answer to a join key listing.
type MachineJoinKeys struct {
	MachineID   string
	MachineName string
	// Enabled reports whether the join service is set up on the machine.
	Enabled bool
	Keys    []JoinKey
	// Error is set if the machine couldn't answer, for example because it's down or runs an older unpackd.
	Error string
}

// JoinKeyOptions are the settings of a new join key.
type JoinKeyOptions struct {
	// URL is the address nodes use to reach the join service, e.g. https://203.0.113.10:8443.
	URL string
	// Name is the machine name, only for a key with one use. Empty: the node's hostname.
	Name string
	// Uses is how many different nodes may use the key. 0 means 1.
	Uses int
	// TTL is how long new nodes may use the key. 0 means 24 hours.
	TTL time.Duration
}
