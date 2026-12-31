package bambu

// x1cFTPSPort is the implicit FTPS port of an X1 Carbon, on the same host as MQTT.
const x1cFTPSPort = "990"

// x1cVerifiedStorageRoots maps each exact ota.sw_ver approved by a live read-only probe to the card root it may
// expose. The reader filters the root to regular .gcode.3mf files only.
func x1cVerifiedStorageRoots() map[string]string {
	return map[string]string{"01.12.01.00": "/"}
}
