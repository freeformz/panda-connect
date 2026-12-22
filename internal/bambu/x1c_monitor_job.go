package bambu

// x1cVerifiedJobPrefixes maps each exact ota.sw_ver to the raw gcode_file prefix, with leading and trailing slashes,
// that a live read-only probe showed to name the verified storage root. It stays empty until such a probe is approved,
// so a storage session publishes no job path.
func x1cVerifiedJobPrefixes() map[string]string {
	return map[string]string{}
}
