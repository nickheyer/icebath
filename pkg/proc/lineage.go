package proc

// lineageMost caps parent-chain walks so cyclic OS process tables always terminate.
const lineageMost = 4096

// Enclosure describes how Started identifies child processes spawned by this process.
type Enclosure int

const (
	// Descendants are identified by walking parent PIDs.
	ByParents Enclosure = iota
	// This process and its descendants share a Windows Job Object they cannot leave.
	ByJob
)
