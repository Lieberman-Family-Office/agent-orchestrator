"""Read Mach CPU time and wakeup counters for the isolated fixture PID."""

import ctypes as c
import json
import sys

pid = int(sys.argv[1])
# sys/resource.h: rusage_info_v0 starts with a UUID followed by ten uint64s.
usage = (c.c_uint64 * 12)()
ratio = (c.c_uint32 * 2)()
if c.CDLL("/usr/lib/libproc.dylib").proc_pid_rusage(pid, 0, c.byref(usage)) != 0:
    raise RuntimeError("Cannot read fixture process counters")
if c.CDLL("/usr/lib/libSystem.B.dylib").mach_timebase_info(c.byref(ratio)) != 0:
    raise RuntimeError("Cannot convert Mach ticks")
print(
    json.dumps(
        {
            "cpuMs": (usage[2] + usage[3]) * ratio[0] / ratio[1] / 1_000_000,
            "packageIdle": usage[4],
            "interrupt": usage[5],
        }
    )
)
