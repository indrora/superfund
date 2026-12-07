package hooks

// Credential is the user and group hooks run as after the privilege drop
// (§9.4). A nil *Credential means "as the server's own user".
type Credential struct {
	User     string
	UID, GID uint32
}
