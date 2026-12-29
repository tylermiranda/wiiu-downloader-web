package ftpworker

import _ "embed"

//go:embed assets/wiiu-autoinstaller.wuhb
var embeddedAutoInstallerWUHB []byte

//go:embed assets/wiiload.wps
var embeddedWiiloadWPS []byte
