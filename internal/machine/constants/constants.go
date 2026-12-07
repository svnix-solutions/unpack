package constants

const (
	// UnpackAPIPort is the TCP port on which each machine serves the Unpack API over the management WireGuard
	// network.
	UnpackAPIPort = 51000
	// UnregistryPort is the TCP port for the embedded container registry listening on the machine IP.
	UnregistryPort = 51500
)
