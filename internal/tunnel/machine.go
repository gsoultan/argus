package tunnel

// MachineHeader carries a fingerprint of the machine an agent runs on, on its
// reports and its tunnel. It is what tells a cloned server, which carries the
// original's credential, from the original.
const MachineHeader = "X-Argus-Machine"
