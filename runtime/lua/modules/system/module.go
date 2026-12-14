// SPDX-License-Identifier: MPL-2.0

package system

import (
	"math"
	"os"
	goruntime "runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"

	lua "github.com/wippyai/go-lua"
	moduleapi "github.com/wippyai/runtime/api/modules"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/api/supervisor"
	apiversion "github.com/wippyai/runtime/api/version"
	registrylua "github.com/wippyai/runtime/runtime/lua/modules/registry"
	"github.com/wippyai/runtime/runtime/security"
)

var (
	moduleTable *lua.LTable
	initOnce    sync.Once
)

func initModuleTable() {
	mod := lua.CreateTable(0, 14)

	mod.RawSetString("memory", createMemoryTable())
	mod.RawSetString("gc", createGCTable())
	mod.RawSetString("runtime", createRuntimeTable())
	mod.RawSetString("process", createProcessTable())
	mod.RawSetString("node", createNodeTable())
	mod.RawSetString("cluster", createClusterTable())
	mod.RawSetString("raft", createRaftTable())
	mod.RawSetString("lock", createLockTable())
	mod.RawSetString("supervisor", createSupervisorTable())
	mod.RawSetString("hosts", createHostsTable())
	mod.RawSetString("source", createSourceTable())
	mod.RawSetString("exit", lua.LGoFunc(exit))
	mod.RawSetString("modules", lua.LGoFunc(modules))
	mod.RawSetString("version", lua.LGoFunc(systemVersion))

	mod.Immutable = true
	moduleTable = mod
}

func systemVersion(l *lua.LState) int {
	l.Push(lua.LString(apiversion.Short()))
	return 1
}

func createSourceTable() *lua.LTable {
	t := lua.CreateTable(0, 1)
	t.RawSetString("load", lua.LGoFunc(loadSources))
	t.Immutable = true
	return t
}

// Module is the system module definition.
var Module = &luaapi.ModuleDef{
	Name:        "system",
	Description: "System runtime, process, and cluster (node/cluster/raft/lock) introspection",
	Class:       []string{luaapi.ClassProcess, luaapi.ClassNondeterministic},
	Build: func() (*lua.LTable, []luaapi.YieldType) {
		initOnce.Do(initModuleTable)
		return moduleTable, nil
	},
	Types: ModuleTypes,
}

func createMemoryTable() *lua.LTable {
	t := lua.CreateTable(0, 5)
	t.RawSetString("stats", lua.LGoFunc(memStats))
	t.RawSetString("allocated", lua.LGoFunc(allocated))
	t.RawSetString("heap_objects", lua.LGoFunc(heapObjects))
	t.RawSetString("set_limit", lua.LGoFunc(setMemoryLimit))
	t.RawSetString("get_limit", lua.LGoFunc(getMemoryLimit))
	t.Immutable = true
	return t
}

func createGCTable() *lua.LTable {
	t := lua.CreateTable(0, 3)
	t.RawSetString("collect", lua.LGoFunc(gcCollect))
	t.RawSetString("set_percent", lua.LGoFunc(setGCPercent))
	t.RawSetString("get_percent", lua.LGoFunc(getGCPercent))
	t.Immutable = true
	return t
}

func createRuntimeTable() *lua.LTable {
	t := lua.CreateTable(0, 3)
	t.RawSetString("goroutines", lua.LGoFunc(numGoroutines))
	t.RawSetString("max_procs", lua.LGoFunc(goMaxProcs))
	t.RawSetString("cpu_count", lua.LGoFunc(numCPU))
	t.Immutable = true
	return t
}

func createProcessTable() *lua.LTable {
	t := lua.CreateTable(0, 5)
	t.RawSetString("pid", lua.LGoFunc(pid))
	t.RawSetString("uid", lua.LGoFunc(uid))
	t.RawSetString("gid", lua.LGoFunc(gid))
	t.RawSetString("hostname", lua.LGoFunc(hostname))
	t.RawSetString("cwd", lua.LGoFunc(cwd))
	t.Immutable = true
	return t
}

func createNodeTable() *lua.LTable {
	t := lua.CreateTable(0, 3)
	t.RawSetString("id", lua.LGoFunc(nodeID))
	t.RawSetString("addr", lua.LGoFunc(nodeAddr))
	t.RawSetString("role", lua.LGoFunc(nodeRole))
	t.Immutable = true
	return t
}

func createClusterTable() *lua.LTable {
	t := lua.CreateTable(0, 3)
	t.RawSetString("members", lua.LGoFunc(clusterMembers))
	t.RawSetString("leader", lua.LGoFunc(clusterLeader))
	t.RawSetString("size", lua.LGoFunc(clusterSize))
	t.Immutable = true
	return t
}

func createRaftTable() *lua.LTable {
	t := lua.CreateTable(0, 6)
	t.RawSetString("is_leader", lua.LGoFunc(raftIsLeader))
	t.RawSetString("is_member", lua.LGoFunc(raftIsMember))
	t.RawSetString("role", lua.LGoFunc(raftRole))
	t.RawSetString("term", lua.LGoFunc(raftTerm))
	t.RawSetString("commit_index", lua.LGoFunc(raftCommitIndex))
	t.RawSetString("stats", lua.LGoFunc(raftStats))
	t.Immutable = true
	return t
}

func createSupervisorTable() *lua.LTable {
	t := lua.CreateTable(0, 2)
	t.RawSetString("state", lua.LGoFunc(supervisorState))
	t.RawSetString("states", lua.LGoFunc(supervisorStates))
	t.Immutable = true
	return t
}

func createHostsTable() *lua.LTable {
	t := lua.CreateTable(0, 2)
	t.RawSetString("list", lua.LGoFunc(hostsList))
	t.RawSetString("processes", lua.LGoFunc(hostsProcesses))
	t.Immutable = true
	return t
}

func memStats(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "memory", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on memory").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	var ms goruntime.MemStats
	goruntime.ReadMemStats(&ms)

	t := l.CreateTable(0, 15)
	t.RawSetString("alloc", lua.LNumber(ms.Alloc))
	t.RawSetString("total_alloc", lua.LNumber(ms.TotalAlloc))
	t.RawSetString("sys", lua.LNumber(ms.Sys))
	t.RawSetString("heap_alloc", lua.LNumber(ms.HeapAlloc))
	t.RawSetString("heap_sys", lua.LNumber(ms.HeapSys))
	t.RawSetString("heap_idle", lua.LNumber(ms.HeapIdle))
	t.RawSetString("heap_in_use", lua.LNumber(ms.HeapInuse))
	t.RawSetString("heap_released", lua.LNumber(ms.HeapReleased))
	t.RawSetString("heap_objects", lua.LNumber(ms.HeapObjects))
	t.RawSetString("stack_in_use", lua.LNumber(ms.StackInuse))
	t.RawSetString("stack_sys", lua.LNumber(ms.StackSys))
	t.RawSetString("mspan_in_use", lua.LNumber(ms.MSpanInuse))
	t.RawSetString("mspan_sys", lua.LNumber(ms.MSpanSys))
	t.RawSetString("num_gc", lua.LNumber(ms.NumGC))
	t.RawSetString("next_gc", lua.LNumber(ms.NextGC))

	l.Push(t)
	l.Push(lua.LNil)
	return 2
}

func allocated(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "memory", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on memory").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	var ms goruntime.MemStats
	goruntime.ReadMemStats(&ms)

	l.Push(lua.LNumber(ms.Alloc))
	l.Push(lua.LNil)
	return 2
}

func heapObjects(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "memory", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on memory").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	var ms goruntime.MemStats
	goruntime.ReadMemStats(&ms)

	l.Push(lua.LNumber(ms.HeapObjects))
	l.Push(lua.LNil)
	return 2
}

// settingInteger rejects lossy numeric conversions before changing a process-wide
// setting. Keep CheckInt64's argument error for non-numeric inputs.
func settingInteger(l *lua.LState) (int64, bool) {
	if n, ok := l.Get(1).(lua.LNumber); ok {
		f := float64(n)
		if f < -0x1p63 || f >= 0x1p63 || math.Trunc(f) != f {
			return 0, false
		}
		return int64(f), true
	}
	return l.CheckInt64(1), true
}

func setMemoryLimit(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.control", "memory_limit", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.control on memory_limit").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	if l.GetTop() < 1 {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "memory limit value required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	limit, ok := settingInteger(l)
	if !ok || limit < -1 {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "limit must be a non-negative integer or -1").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}
	if limit == -1 {
		limit = math.MaxInt64
	}

	prev := debug.SetMemoryLimit(limit)

	l.Push(lua.LInteger(prev))
	l.Push(lua.LNil)
	return 2
}

func getMemoryLimit(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "memory_limit", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on memory_limit").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	current := debug.SetMemoryLimit(-1)

	l.Push(lua.LInteger(current))
	l.Push(lua.LNil)
	return 2
}

func gcCollect(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.gc", "gc", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.gc on gc").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	goruntime.GC()

	l.Push(lua.LBool(true))
	l.Push(lua.LNil)
	return 2
}

func setGCPercent(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.gc", "gc_percent", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.gc on gc_percent").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	if l.GetTop() < 1 {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "percent value required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	// Go narrows the percentage to int32. Normalize negative settings
	// before conversion so they always disable percentage-based GC.
	percent, ok := settingInteger(l)
	if !ok || percent > math.MaxInt32 {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "percent must be an integer no greater than 2147483647").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}
	if percent < 0 {
		percent = -1
	}
	exact := l.OptBool(2, false)
	old := debug.SetGCPercent(int(percent))
	if old < 0 && !exact {
		old = 100
	}

	l.Push(lua.LNumber(old))
	l.Push(lua.LNil)
	return 2
}

// metrics.Read writes its result into the supplied sample. Share the buffer
// across reads, and copy the scalar while the buffer is locked.
var (
	gcSampleMu sync.Mutex
	gcSample   = []metrics.Sample{{Name: "/gc/gogc:percent"}}
)

func getGCPercent(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "gc_percent", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on gc_percent").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	exact := l.OptBool(1, false)
	// Read without temporarily disabling percentage-based collection.
	gcSampleMu.Lock()
	metrics.Read(gcSample)
	percent := gcSample[0].Value.Uint64()
	gcSampleMu.Unlock()
	// Go exports its disabled value (-1) as an unsigned metric.
	if percent == math.MaxUint64 {
		if exact {
			l.Push(lua.LNumber(-1))
		} else {
			l.Push(lua.LNumber(100))
		}
	} else {
		l.Push(lua.LNumber(percent))
	}

	l.Push(lua.LNil)
	return 2
}

func numGoroutines(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "goroutines", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on goroutines").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	l.Push(lua.LNumber(goruntime.NumGoroutine()))
	l.Push(lua.LNil)
	return 2
}

func goMaxProcs(l *lua.LState) int {
	if l.GetTop() > 0 {
		if !security.IsAllowed(l.Context(), "system.control", "gomaxprocs", nil) {
			l.Push(lua.LNil)
			l.Push(lua.NewLuaError(l, "permission denied: system.control on gomaxprocs").WithKind(lua.PermissionDenied).WithRetryable(false))
			return 2
		}
		// The Go scheduler stores the processor count as an int32.
		n, ok := settingInteger(l)
		if !ok || n <= 0 || n > math.MaxInt32 {
			l.Push(lua.LNil)
			l.Push(lua.NewLuaError(l, "GOMAXPROCS must be an integer from 1 through 2147483647").WithKind(lua.Invalid).WithRetryable(false))
			return 2
		}
		prev := goruntime.GOMAXPROCS(int(n))
		l.Push(lua.LNumber(prev))
	} else {
		if !security.IsAllowed(l.Context(), "system.read", "gomaxprocs", nil) {
			l.Push(lua.LNil)
			l.Push(lua.NewLuaError(l, "permission denied: system.read on gomaxprocs").WithKind(lua.PermissionDenied).WithRetryable(false))
			return 2
		}
		l.Push(lua.LNumber(goruntime.GOMAXPROCS(0)))
	}
	l.Push(lua.LNil)
	return 2
}

func numCPU(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "cpu", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on cpu").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	l.Push(lua.LNumber(goruntime.NumCPU()))
	l.Push(lua.LNil)
	return 2
}

func pid(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "pid", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on pid").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	l.Push(lua.LNumber(os.Getpid()))
	l.Push(lua.LNil)
	return 2
}

// uid and gid report the operating system user and group this process runs
// as, so a host can hand its own identity to a child it starts, such as a
// container that must own the files it shares with the host. A platform
// without process user IDs reports Unavailable.
func uid(l *lua.LState) int {
	return processID(l, "uid", os.Getuid())
}

func gid(l *lua.LState) int {
	return processID(l, "gid", os.Getgid())
}

func processID(l *lua.LState, resource string, id int) int {
	if !security.IsAllowed(l.Context(), "system.read", resource, nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on "+resource).WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}
	if id < 0 {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "process "+resource+" is not available on this platform").WithKind(lua.Unavailable).WithRetryable(false))
		return 2
	}
	l.Push(lua.LNumber(id))
	l.Push(lua.LNil)
	return 2
}

func cwd(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "cwd", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on cwd").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	dir, err := os.Getwd()
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.WrapErrorWithLua(l, err, "get working directory").WithKind(lua.Internal).WithRetryable(false))
		return 2
	}

	l.Push(lua.LString(dir))
	l.Push(lua.LNil)
	return 2
}

func hostname(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "hostname", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on hostname").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	name, err := os.Hostname()
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.WrapErrorWithLua(l, err, "get hostname").WithKind(lua.Internal).WithRetryable(false))
		return 2
	}

	l.Push(lua.LString(name))
	l.Push(lua.LNil)
	return 2
}

func exit(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.exit", "", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.exit").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	code := 0
	if l.GetTop() > 0 {
		code = l.CheckInt(1)
	}

	supervisor.TriggerShutdown(l.Context(), code)

	l.Push(lua.LBool(true))
	l.Push(lua.LNil)
	return 2
}

func modules(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "modules", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on modules").WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	cm := luaapi.GetCodeManager(l.Context())
	if cm == nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "code manager not available").WithKind(lua.Internal).WithRetryable(false))
		return 2
	}

	mods := cm.GetModules()
	result := l.CreateTable(len(mods), 0)

	for i, mod := range mods {
		modTable := l.CreateTable(0, 3)
		modTable.RawSetString("name", lua.LString(mod.Name))
		modTable.RawSetString("description", lua.LString(mod.Description))

		classTable := l.CreateTable(len(mod.Class), 0)
		for j, class := range mod.Class {
			classTable.RawSetInt(j+1, lua.LString(class))
		}
		modTable.RawSetString("class", classTable)

		result.RawSetInt(i+1, modTable)
	}

	l.Push(result)
	l.Push(lua.LNil)
	return 2
}

func loadSources(l *lua.LState) int {
	if !security.IsAllowed(l.Context(), "system.read", "sources", nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "permission denied: system.read on sources").
			WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	registry := moduleapi.GetSourceRegistry(l.Context())
	if registry == nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "deployment source registry not available").
			WithKind(lua.Internal).WithRetryable(false))
		return 2
	}
	loaded, err := registry.Load(l.Context())
	if err != nil {
		l.Push(lua.LNil)
		// Source load errors can contain runtime-private filesystem paths. Keep
		// that backing identity behind the system.source boundary.
		l.Push(lua.NewLuaError(l, "failed to load deployment sources").
			WithKind(lua.Internal).WithRetryable(false))
		return 2
	}
	entries, err := registrylua.EntriesToTable(l, loaded.Entries)
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.WrapErrorWithLua(l, err, "convert deployment source entry").
			WithKind(lua.Internal).WithRetryable(false))
		return 2
	}
	owners := l.CreateTable(len(loaded.Owners), 0)
	for i, owner := range loaded.Owners {
		owners.RawSetInt(i+1, lua.LString(owner))
	}
	result := l.CreateTable(0, 2)
	result.RawSetString("owners", owners)
	result.RawSetString("entries", entries)
	l.Push(result)
	l.Push(lua.LNil)
	return 2
}
