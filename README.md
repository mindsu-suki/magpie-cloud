# magpie-cloud

Automated Windows builds for the **cloud-only Magpie client**:

- Local gateway disabled (`CloudOnly = true`), zero local ports opened
- Local agents write your cloud Magpie server URL and API key directly
- Providers, routing groups, gateway keys, usage, and quotas read/write cloud directly
- Library splits cleanly: **MCP, Skills, Instructions, and Memory** use cloud (merged with local `agents` view); all remaining Library sections stay local
- In-app **Check / Restart to update** downloads `magpie-cloud-windows-amd64.exe` from this repository's Releases, verifies `SHA256SUMS`, swaps the executable, and restarts with zero local compilation

## How it builds

Every day (and on manual trigger or push to `main`), GitHub Actions fetches the latest `yetone/magpie`, overlays `overlay/`, applies `cloud.patch`, runs the cloud-mode unit tests, cross-compiles `magpie-cloud-windows-amd64.exe` with `CGO_ENABLED=0`, and publishes a new GitHub Release.

If upstream changes lines touched by `cloud.patch`, the workflow fails cleanly without replacing the previous working release.
