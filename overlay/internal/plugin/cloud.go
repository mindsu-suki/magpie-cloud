package plugin

// Cloud-only builds never run local Bun plugin hosts. Disabling the host and
// background listing in init ensures neither the launcher process nor the main
// process can spawn magpie-bun.exe before gui.startBackend runs.
func init() {
	DisableHost.Store(true)
	noBackgroundList.Store(true)
	noPageServices.Store(true)
}
