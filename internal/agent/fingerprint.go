package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
)

// MachineFingerprint identifies the machine the agent runs on, so a clone of
// an enrolled server is told from it. A clone copies the disk, and with it
// /etc/machine-id, unless someone resets it; the hardware's UUID, which a
// hypervisor or cloud gives each new machine, is what differs then. Both go
// in, so either changing is enough. "" when neither can be read, and then
// nothing is compared.
func MachineFingerprint() string {
	return fingerprint(machineIDPath, productUUIDPath)
}

func fingerprint(machineID, productUUID string) string {
	read := func(path string) string {
		if path == "" {
			return ""
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.ToLower(strings.TrimSpace(string(b)))
	}
	id := read(machineID)
	if machineID == "" {
		id = strings.ToLower(platformMachineID())
	}
	hw := read(productUUID)
	if id == "" && hw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id + "\n" + hw))
	return hex.EncodeToString(sum[:16])
}
