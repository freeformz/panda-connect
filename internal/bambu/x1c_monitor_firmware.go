package bambu

// x1cFTPSPort is the implicit FTPS port of an X1 Carbon, on the same host as MQTT.
const x1cFTPSPort = "990"

// x1cVerifiedStorageRoots maps each exact ota.sw_ver approved by a live read-only probe to the card root it may
// expose. It stays empty until such a probe is approved: no X1C firmware is verified for storage, so no production
// session offers files.
func x1cVerifiedStorageRoots() map[string]string {
	return map[string]string{}
}
