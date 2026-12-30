package agent

// Where the agent keeps things on Windows. Everything is under
// %ProgramData%\Argus, which the agent locks to SYSTEM and Administrators
// (see ProtectStateDir) before it writes anything there.
const (
	socketPath = `C:\ProgramData\Argus\collector.sock`
	// SecretsSocketPath is where a process that is not root asks the agent
	// for a secret (internal/agent/secretclient); "" where there is none.
	SecretsSocketPath = ""

	// DefaultStateDir holds the enrollment, posture, heartbeat and spool.
	DefaultStateDir = `C:\ProgramData\Argus`
	// DefaultRecordingsDir is where recordings are written.
	DefaultRecordingsDir = `C:\ProgramData\Argus\recordings`
	// DefaultShimPath is unused: the sshd hook is not ported yet.
	DefaultShimPath = ""

	// systemPasswd is empty: accounts come from the local account database.
	systemPasswd = ""
	// systemShadow says which accounts have a password; "" where there is none.
	systemShadow  = ""
	osReleasePath = ""
	machineIDPath = ""
	// productUUIDPath: platformMachineID is the hardware\'s here.
	productUUIDPath = ""

	sshdConfigPath = `C:\ProgramData\ssh\sshd_config`
	// adminKeysFile is where Windows' OpenSSH reads the keys of every
	// member of Administrators, instead of their homes.
	adminKeysFile = `C:\ProgramData\ssh\administrators_authorized_keys`

	sessionLang = ""
)
