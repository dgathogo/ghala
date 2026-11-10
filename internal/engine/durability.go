package engine

import (
	"os"

	"github.com/dgathogo/zenithdb/internal/storage"
)

// Durability selects the guarantee a commit makes about a transaction before
// Commit returns. It trades write latency for how much a committed transaction
// can survive. The zero value is DurabilityProcessCrash.
type Durability uint8

const (
	// DurabilityProcessCrash: a committed transaction survives a crash of this
	// process but not an OS crash or power loss. Commit writes the WAL frames
	// and the commit mark to the operating system but does not flush them;
	// durability is established by the next checkpoint. It is the fastest mode
	// and the default.
	DurabilityProcessCrash Durability = iota

	// DurabilityOSCrash: a committed transaction survives an OS crash. Commit
	// fsyncs the WAL to the operating system's write cache. On macOS the
	// drive's volatile cache can still lose it on power loss; use
	// DurabilityPowerLoss for power-loss safety.
	DurabilityOSCrash

	// DurabilityPowerLoss: a committed transaction survives power loss. Commit
	// flushes the WAL to physical media (F_FULLFSYNC on macOS). It is the
	// slowest mode.
	DurabilityPowerLoss
)

// String returns the mode's name, matching the DSN value.
func (d Durability) String() string {
	switch d {
	case DurabilityOSCrash:
		return "os-crash"
	case DurabilityPowerLoss:
		return "power-loss"
	default:
		return "process-crash"
	}
}

// commitSyncFor returns the WAL commit barrier for a durability mode. A nil
// barrier defers durability to the next checkpoint. The returned closures read
// the storage package variables at call time, so tests that substitute them
// observe the substitution.
func commitSyncFor(d Durability) func(*os.File) error {
	switch d {
	case DurabilityOSCrash:
		return func(f *os.File) error { return storage.SyncFileData(f) }
	case DurabilityPowerLoss:
		return func(f *os.File) error { return storage.SyncFile(f) }
	default:
		return nil
	}
}
