package term

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// isPtMaster is the TIOCISPTMASTER request, which only a master cloned from /dev/ptmx answers
const isPtMaster = 0x20007455

// native allocates a PTY by cloning /dev/ptmx and opening the slave device the clone's device number names.
func native() (ends, bool) {
	master, err := open("/dev/ptmx")
	if err != nil {
		return ends{}, false
	}
	var st unix.Stat_t
	if unix.IoctlSetInt(master, isPtMaster, 0) != nil || unix.Fstat(master, &st) != nil {
		unix.Close(master)
		return ends{}, false
	}
	name := "/dev/pts/" + strconv.FormatUint(uint64(unix.Minor(uint64(st.Rdev))), 10)
	slave, err := open(name)
	if err != nil {
		unix.Close(master)
		return ends{}, false
	}
	return ends{master: master, slave: slave, mname: "/dev/ptmx", sname: name}, true
}
