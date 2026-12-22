/*
Copyright (C) 2024-2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "os"
import "fmt"
import "sync"
import "time"
import "bufio"
import "runtime"
import "strconv"
import "strings"
import "encoding/json"
import "path/filepath"
import "github.com/dc0d/onexit"
import "github.com/launix-de/memcp/scm"

type SettingsT struct {
	// ReplicationUUID is initialized once before replication starts and remains
	// immutable for this installation. It is also the reconnect secret.
	ReplicationUUID        string `json:",omitempty"`
	PHPIMAPBinary          string // NTS PHP CLI with native IMAP; empty disables the isolated adapter.
	PHPThreads             int64  // Global PHP startup setting; changes require a restart.
	PHPMemoryLimit         int64  // Global PHP startup setting; changes require a restart.
	PHPMaxWaitMilliseconds int64  // Global PHP startup setting; changes require a restart.
	PHPMaxExecutionSeconds int64  // Global PHP request limit; 0 disables it. Changes require a restart.
	PHPOutputBuffer        int64  // Global PHP startup setting; changes require a restart.
	PHPOpcacheMemory       int64  // Global PHP startup setting; changes require a restart.

	Backtrace              bool
	Trace                  bool
	TracePrint             bool
	TracePrintMaxLength    int // max TracePrint record bytes before a visible marker (0 = unlimited)
	PartitionMaxDimensions int
	DefaultEngine          string
	UniqueScaleFactor      int // Node-wide UNIQUE stripe pool; 0 = one stripe, otherwise CPU multiplier. Restart required.
	ShardSize              uint
	AnalyzeMinItems        int
	IndexThreshold         int   // min shard rows before creating a new adaptive index (0 = default 5)
	ShardRamPercent        int   // cold cluster shard admission fraction of node budget; default 50
	MaxRamPercent          int   // 0 = default (50%), otherwise 1-100; total memory budget
	MinRamBytes            int64 // 0 = disabled; eviction floor for tracked cache memory, even under system pressure
	MaxRamBytes            int64 // 0 = use MaxRamPercent; >0 = override total budget in bytes
	MaxPersistPercent      int   // 0 = default (30%), otherwise 1-100; budget for persisted shards+indexes
	MaxPersistBytes        int64 // 0 = use MaxPersistPercent; >0 = override persisted budget in bytes
	MaintenanceRamPercent  int   // 0 = default (50% of MaxRam); maintenance scratch-memory budget
	MaintenanceRamBytes    int64 // 0 = use MaintenanceRamPercent; >0 = override maintenance budget in bytes
	MetricsTracing         bool  // when true, periodically insert metrics into system.perf_metrics
	MetricsTracingInterval int   // interval in seconds (0 = default 60s)
	ShutdownDrainSeconds   int   // seconds to wait for in-flight requests during shutdown (0 = default 10s)
	LogJIT                 bool  // when true, log JIT compilation (serialized proc + hexdump)
	ScanDebugging          bool  // when true, log every scan/scan_order: db+table+boundaries+index; also overrides AnalyzeMinItems for scan statistics
	ExplainWidth           int   // max chars before EXPLAIN pretty-prints a sub-expression on multiple lines (0 = default 20)
	JoinReorderDPBudget    int   // maximum connected subsets retained by exact DPHyp (0 = default 256)
	ErrorQueryLog          bool  // when true, log failed queries to system_statistic.errors
	MaxErrorQueryLog       int   // max rows in error log (0 = unlimited)
	PrintLog               bool  // when true, log (print) output to system_statistic.logs
	MaxPrintLog            int   // max rows in print log (0 = unlimited); trimmed in 15min cron
	CreateTableTriggers    []CreateTableTriggerRegistration
}

type CreateTableTriggerRegistration struct {
	Schema   string
	Table    string
	Name     string
	Source   string
	Language string
	Hidden   bool
	Priority int
	Async    bool
	Func     scm.Scmer
}

type persistedCreateTableTriggerRegistration struct {
	Schema          string     `json:"schema"`
	Table           string     `json:"table"`
	Name            string     `json:"name"`
	Source          string     `json:"source,omitempty"`
	Language        string     `json:"language,omitempty"`
	LegacySourceSQL string     `json:"source_sql,omitempty"`
	Hidden          bool       `json:"hidden,omitempty"`
	Priority        int        `json:"priority,omitempty"`
	Async           bool       `json:"async,omitempty"`
	Func            *scm.Scmer `json:"func,omitempty"`
}

func (r CreateTableTriggerRegistration) MarshalJSON() ([]byte, error) {
	persist := persistedCreateTableTriggerRegistration{
		Schema: r.Schema, Table: r.Table, Name: r.Name,
		Source: r.Source, Language: r.Language,
		Hidden: r.Hidden, Priority: r.Priority, Async: r.Async,
	}
	if r.Language == "" {
		fn := r.Func
		persist.Func = &fn
	}
	return json.Marshal(persist)
}

func (r *CreateTableTriggerRegistration) UnmarshalJSON(data []byte) error {
	var persist persistedCreateTableTriggerRegistration
	if err := json.Unmarshal(data, &persist); err != nil {
		return err
	}
	r.Schema, r.Table, r.Name = persist.Schema, persist.Table, persist.Name
	r.Source, r.Language = persist.Source, persist.Language
	if r.Source == "" && persist.LegacySourceSQL != "" {
		r.Source, r.Language = persist.LegacySourceSQL, "sql"
	}
	r.Hidden, r.Priority, r.Async = persist.Hidden, persist.Priority, persist.Async
	r.Func = scm.NewNil()
	if persist.Func != nil {
		r.Func = *persist.Func
	}
	return nil
}

func (r CreateTableTriggerRegistration) triggerDescription() TriggerDescription {
	return TriggerDescription{
		Name:     r.Name,
		Timing:   AfterCreateTable,
		Func:     r.Func,
		Source:   r.Source,
		Language: r.Language,
		Hidden:   r.Hidden,
		Priority: r.Priority,
		Async:    r.Async,
	}
}

var Settings = SettingsT{
	PHPThreads:             4,
	PHPMemoryLimit:         1073741824,
	PHPMaxWaitMilliseconds: 30000,
	PHPMaxExecutionSeconds: 900,
	PHPOutputBuffer:        4096,
	PHPOpcacheMemory:       536870912,

	PartitionMaxDimensions: 10,
	DefaultEngine:          "safe",
	ShardSize:              60000,
	UniqueScaleFactor:      4,
	ShardRamPercent:        50,
	AnalyzeMinItems:        50,
	IndexThreshold:         5,
	ExplainWidth:           20,
	JoinReorderDPBudget:    256,
}

// settingsMu serializes settings API changes and PHP startup snapshots.
var settingsMu sync.Mutex

// PHPConfig holds one consistent snapshot for initializing the shared PHP runtime.
type PHPConfig struct {
	IMAPBinary                                                                                  string
	Threads, MemoryLimit, MaxWaitMilliseconds, MaxExecutionSeconds, OutputBuffer, OpcacheMemory int64
}

func PHPStartupSettings() PHPConfig {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	return PHPConfig{Settings.PHPIMAPBinary, Settings.PHPThreads, Settings.PHPMemoryLimit, Settings.PHPMaxWaitMilliseconds, Settings.PHPMaxExecutionSeconds, Settings.PHPOutputBuffer, Settings.PHPOpcacheMemory}
}

func validatePHPSetting(key string, value scm.Scmer, minimum, maximum int64) int64 {
	if !value.IsInt() && !value.IsFloat() {
		panic(key + " requires a numeric value")
	}
	n := scm.ToFloat(value)
	if n < float64(minimum) || n > float64(maximum) || n != float64(int64(n)) {
		panic(fmt.Sprintf("%s must be a whole number between %d and %d", key, minimum, maximum))
	}
	return int64(n)
}

var createTableTriggerMu sync.Mutex

func registerCreateTableTrigger(reg CreateTableTriggerRegistration) {
	createTableTriggerMu.Lock()
	defer createTableTriggerMu.Unlock()
	for i, existing := range Settings.CreateTableTriggers {
		if existing.Schema == reg.Schema && existing.Table == reg.Table && existing.Name == reg.Name {
			Settings.CreateTableTriggers[i] = reg
			return
		}
	}
	Settings.CreateTableTriggers = append(Settings.CreateTableTriggers, reg)
}

func dropCreateTableTrigger(schema, table, name string) bool {
	createTableTriggerMu.Lock()
	defer createTableTriggerMu.Unlock()
	for i, existing := range Settings.CreateTableTriggers {
		if existing.Schema == schema && existing.Table == table && existing.Name == name {
			Settings.CreateTableTriggers = append(Settings.CreateTableTriggers[:i], Settings.CreateTableTriggers[i+1:]...)
			return true
		}
	}
	return false
}

func getCreateTableTriggers(schema, table string) []CreateTableTriggerRegistration {
	createTableTriggerMu.Lock()
	defer createTableTriggerMu.Unlock()
	result := make([]CreateTableTriggerRegistration, 0, len(Settings.CreateTableTriggers))
	for _, existing := range Settings.CreateTableTriggers {
		if existing.Schema == schema && existing.Table == table {
			result = append(result, existing)
		}
	}
	return result
}

// call this after you filled Settings
// saveSettings is the ordinary local installation-settings checkpoint. Database
// backends may be shared, but node identity and local process settings are not.
func saveSettings() error {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	data, err := json.Marshal(Settings)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Basepath, 0750); err != nil {
		return err
	}
	file, err := os.CreateTemp(Basepath, ".settings-tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(Basepath, "settings.json")); err != nil {
		return err
	}
	dir, err := os.Open(Basepath)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func InitSettings() {
	if Settings.UniqueScaleFactor < 0 {
		panic("UniqueScaleFactor must be non-negative")
	}
	uniquePoolStartupFactor.Store(int64(Settings.UniqueScaleFactor))
	scm.SettingsHaveGoodBacktraces = Settings.Backtrace
	scm.SetTrace(Settings.Trace)
	scm.TracePrint = Settings.TracePrint
	scm.SetTracePrintMaxLength(Settings.TracePrintMaxLength)
	scm.JITLog = Settings.LogJIT
	onexit.Register(func() { scm.SetTrace(false) }) // close trace file on exit
	InitCacheManager()
}

func ChangeSettings(a ...scm.Scmer) scm.Scmer {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	// schema, filename
	if len(a) == 0 {
		return scm.NewSlice([]scm.Scmer{
			scm.NewString("PHPIMAPBinary"), scm.NewString(Settings.PHPIMAPBinary),
			scm.NewString("PHPThreads"), scm.NewInt(Settings.PHPThreads),
			scm.NewString("PHPMemoryLimit"), scm.NewInt(Settings.PHPMemoryLimit),
			scm.NewString("PHPMaxWaitMilliseconds"), scm.NewInt(Settings.PHPMaxWaitMilliseconds),
			scm.NewString("PHPMaxExecutionSeconds"), scm.NewInt(Settings.PHPMaxExecutionSeconds),
			scm.NewString("PHPOutputBuffer"), scm.NewInt(Settings.PHPOutputBuffer),
			scm.NewString("PHPOpcacheMemory"), scm.NewInt(Settings.PHPOpcacheMemory),

			scm.NewString("Backtrace"), scm.NewBool(Settings.Backtrace),
			scm.NewString("Trace"), scm.NewBool(Settings.Trace),
			scm.NewString("TracePrint"), scm.NewBool(Settings.TracePrint),
			scm.NewString("TracePrintMaxLength"), scm.NewInt(int64(Settings.TracePrintMaxLength)),
			scm.NewString("PartitionMaxDimensions"), scm.NewInt(int64(Settings.PartitionMaxDimensions)),
			scm.NewString("DefaultEngine"), scm.NewString(Settings.DefaultEngine),
			scm.NewString("ShardSize"), scm.NewInt(int64(Settings.ShardSize)),
			scm.NewString("UniqueScaleFactor"), scm.NewInt(int64(Settings.UniqueScaleFactor)),
			scm.NewString("UniqueLockStripes"), scm.NewInt(int64(len(nodeUniqueWriteLocks().stripes))),
			scm.NewString("AnalyzeMinItems"), scm.NewInt(int64(Settings.AnalyzeMinItems)),
			scm.NewString("IndexThreshold"), scm.NewInt(int64(Settings.IndexThreshold)),
			scm.NewString("ShardRamPercent"), scm.NewInt(int64(Settings.ShardRamPercent)),
			scm.NewString("MaxRamPercent"), scm.NewInt(int64(Settings.MaxRamPercent)),
			scm.NewString("MaxRamBytes"), scm.NewInt(Settings.MaxRamBytes),
			scm.NewString("MinRamBytes"), scm.NewInt(Settings.MinRamBytes),
			scm.NewString("MaxPersistPercent"), scm.NewInt(int64(Settings.MaxPersistPercent)),
			scm.NewString("MaxPersistBytes"), scm.NewInt(Settings.MaxPersistBytes),
			scm.NewString("MaintenanceRamPercent"), scm.NewInt(int64(Settings.MaintenanceRamPercent)),
			scm.NewString("MaintenanceRamBytes"), scm.NewInt(Settings.MaintenanceRamBytes),
			scm.NewString("MetricsTracing"), scm.NewBool(Settings.MetricsTracing),
			scm.NewString("MetricsTracingInterval"), scm.NewInt(int64(Settings.MetricsTracingInterval)),
			scm.NewString("ShutdownDrainSeconds"), scm.NewInt(int64(Settings.ShutdownDrainSeconds)),
			scm.NewString("LogJIT"), scm.NewBool(Settings.LogJIT),
			scm.NewString("ScanDebugging"), scm.NewBool(Settings.ScanDebugging),
			scm.NewString("ExplainWidth"), scm.NewInt(int64(Settings.ExplainWidth)),
			scm.NewString("JoinReorderDPBudget"), scm.NewInt(int64(Settings.JoinReorderDPBudget)),
			scm.NewString("ErrorQueryLog"), scm.NewBool(Settings.ErrorQueryLog),
			scm.NewString("MaxErrorQueryLog"), scm.NewInt(int64(Settings.MaxErrorQueryLog)),
			scm.NewString("PrintLog"), scm.NewBool(Settings.PrintLog),
			scm.NewString("MaxPrintLog"), scm.NewInt(int64(Settings.MaxPrintLog)),
		})
	} else if len(a) == 1 {
		switch scm.String(a[0]) {
		case "PHPIMAPBinary":
			return scm.NewString(Settings.PHPIMAPBinary)
		case "PHPThreads":
			return scm.NewInt(Settings.PHPThreads)
		case "PHPMemoryLimit":
			return scm.NewInt(Settings.PHPMemoryLimit)
		case "PHPMaxWaitMilliseconds":
			return scm.NewInt(Settings.PHPMaxWaitMilliseconds)
		case "PHPMaxExecutionSeconds":
			return scm.NewInt(Settings.PHPMaxExecutionSeconds)
		case "PHPOutputBuffer":
			return scm.NewInt(Settings.PHPOutputBuffer)
		case "PHPOpcacheMemory":
			return scm.NewInt(Settings.PHPOpcacheMemory)
		case "Backtrace":
			return scm.NewBool(Settings.Backtrace)
		case "Trace":
			return scm.NewBool(Settings.Trace)
		case "TracePrint":
			return scm.NewBool(Settings.TracePrint)
		case "TracePrintMaxLength":
			return scm.NewInt(int64(Settings.TracePrintMaxLength))
		case "PartitionMaxDimensions":
			return scm.NewInt(int64(Settings.PartitionMaxDimensions))
		case "DefaultEngine":
			return scm.NewString(Settings.DefaultEngine)
		case "UniqueScaleFactor":
			return scm.NewInt(int64(Settings.UniqueScaleFactor))
		case "UniqueLockStripes":
			return scm.NewInt(int64(len(nodeUniqueWriteLocks().stripes)))
		case "ShardSize":
			return scm.NewInt(int64(Settings.ShardSize))
		case "AnalyzeMinItems":
			return scm.NewInt(int64(Settings.AnalyzeMinItems))
		case "IndexThreshold":
			return scm.NewInt(int64(Settings.IndexThreshold))
		case "ShardRamPercent":
			return scm.NewInt(int64(Settings.ShardRamPercent))
		case "MaxRamPercent":
			return scm.NewInt(int64(Settings.MaxRamPercent))
		case "MinRamBytes":
			return scm.NewInt(Settings.MinRamBytes)
		case "MaxRamBytes":
			return scm.NewInt(Settings.MaxRamBytes)
		case "MaxPersistPercent":
			return scm.NewInt(int64(Settings.MaxPersistPercent))
		case "MaxPersistBytes":
			return scm.NewInt(Settings.MaxPersistBytes)
		case "MaintenanceRamPercent":
			return scm.NewInt(int64(Settings.MaintenanceRamPercent))
		case "MaintenanceRamBytes":
			return scm.NewInt(Settings.MaintenanceRamBytes)
		case "MetricsTracing":
			return scm.NewBool(Settings.MetricsTracing)
		case "MetricsTracingInterval":
			return scm.NewInt(int64(Settings.MetricsTracingInterval))
		case "ShutdownDrainSeconds":
			return scm.NewInt(int64(Settings.ShutdownDrainSeconds))
		case "LogJIT":
			return scm.NewBool(Settings.LogJIT)
		case "ScanDebugging":
			return scm.NewBool(Settings.ScanDebugging)
		case "ExplainWidth":
			return scm.NewInt(int64(Settings.ExplainWidth))
		case "JoinReorderDPBudget":
			return scm.NewInt(int64(Settings.JoinReorderDPBudget))
		case "ErrorQueryLog":
			return scm.NewBool(Settings.ErrorQueryLog)
		case "MaxErrorQueryLog":
			return scm.NewInt(int64(Settings.MaxErrorQueryLog))
		case "PrintLog":
			return scm.NewBool(Settings.PrintLog)
		case "MaxPrintLog":
			return scm.NewInt(int64(Settings.MaxPrintLog))
		default:
			panic("unknown setting: " + scm.String(a[0]))
		}
	} else {
		switch scm.String(a[0]) {
		case "PHPIMAPBinary":
			if !a[1].IsString() {
				panic("PHPIMAPBinary requires a string")
			}
			Settings.PHPIMAPBinary = a[1].String()
		case "PHPThreads":
			Settings.PHPThreads = validatePHPSetting("PHPThreads", a[1], 1, 1024)
		case "PHPMemoryLimit":
			Settings.PHPMemoryLimit = validatePHPSetting("PHPMemoryLimit", a[1], 8388608, 9007199254740991)
		case "PHPMaxWaitMilliseconds":
			Settings.PHPMaxWaitMilliseconds = validatePHPSetting("PHPMaxWaitMilliseconds", a[1], 0, 86400000)
		case "PHPMaxExecutionSeconds":
			Settings.PHPMaxExecutionSeconds = validatePHPSetting("PHPMaxExecutionSeconds", a[1], 0, 86400)
		case "PHPOutputBuffer":
			Settings.PHPOutputBuffer = validatePHPSetting("PHPOutputBuffer", a[1], 0, 2147483647)
		case "PHPOpcacheMemory":
			Settings.PHPOpcacheMemory = validatePHPSetting("PHPOpcacheMemory", a[1], 33554432, 1099511627776)
		case "Backtrace":
			Settings.Backtrace = scm.ToBool(a[1])
			scm.SettingsHaveGoodBacktraces = Settings.Backtrace
		case "Trace":
			Settings.Trace = scm.ToBool(a[1])
			scm.SetTrace(Settings.Trace)
		case "TracePrint":
			Settings.TracePrint = scm.ToBool(a[1])
			scm.TracePrint = Settings.TracePrint
		case "TracePrintMaxLength":
			Settings.TracePrintMaxLength = scm.ToInt(a[1])
			if Settings.TracePrintMaxLength < 0 {
				Settings.TracePrintMaxLength = 0
			}
			scm.SetTracePrintMaxLength(Settings.TracePrintMaxLength)
		case "PartitionMaxDimensions":
			Settings.PartitionMaxDimensions = scm.ToInt(a[1])
		case "DefaultEngine":
			Settings.DefaultEngine = scm.String(a[1])
		case "UniqueScaleFactor":
			if !a[1].IsInt() || a[1].Int() < 0 || a[1].Int() > int64(int(^uint(0)>>1)/runtime.GOMAXPROCS(0)/64) {
				panic("UniqueScaleFactor requires a non-negative integer fitting the node's address space")
			}
			Settings.UniqueScaleFactor = int(a[1].Int())
		case "UniqueLockStripes":
			panic("UniqueLockStripes is read-only")
		case "ShardSize":
			Settings.ShardSize = uint(scm.ToInt(a[1]))
		case "AnalyzeMinItems":
			Settings.AnalyzeMinItems = scm.ToInt(a[1])
		case "IndexThreshold":
			Settings.IndexThreshold = scm.ToInt(a[1])
		case "MinRamBytes":
			value := a[1].Int()
			if value < 0 {
				panic("MinRamBytes must be non-negative")
			}
			Settings.MinRamBytes = value
			total, persisted := computeMemoryBudgets()
			GlobalCache.UpdateBudget(total, persisted, value)
		case "ShardRamPercent":
			percent := scm.ToInt(a[1])
			if percent < 1 || percent > 100 {
				panic("ShardRamPercent must be between 1 and 100")
			}
			Settings.ShardRamPercent = percent
			GlobalCache.SetShardRAMPercent(percent)
		case "MaxRamPercent":
			Settings.MaxRamPercent = scm.ToInt(a[1])
			total, persisted := computeMemoryBudgets()
			GlobalCache.UpdateBudget(total, persisted, Settings.MinRamBytes)
			GlobalMaintenanceRAMBudget.SetCapacity(computeMaintenanceMemoryBudget(total))
		case "MaxRamBytes":
			Settings.MaxRamBytes = int64(scm.ToInt(a[1]))
			total, persisted := computeMemoryBudgets()
			GlobalCache.UpdateBudget(total, persisted, Settings.MinRamBytes)
			GlobalMaintenanceRAMBudget.SetCapacity(computeMaintenanceMemoryBudget(total))
		case "MaxPersistPercent":
			Settings.MaxPersistPercent = scm.ToInt(a[1])
			total, persisted := computeMemoryBudgets()
			GlobalCache.UpdateBudget(total, persisted, Settings.MinRamBytes)
		case "MaxPersistBytes":
			Settings.MaxPersistBytes = int64(scm.ToInt(a[1]))
			total, persisted := computeMemoryBudgets()
			GlobalCache.UpdateBudget(total, persisted, Settings.MinRamBytes)
		case "MaintenanceRamPercent":
			Settings.MaintenanceRamPercent = scm.ToInt(a[1])
			total, _ := computeMemoryBudgets()
			GlobalMaintenanceRAMBudget.SetCapacity(computeMaintenanceMemoryBudget(total))
		case "MaintenanceRamBytes":
			Settings.MaintenanceRamBytes = int64(scm.ToInt(a[1]))
			total, _ := computeMemoryBudgets()
			GlobalMaintenanceRAMBudget.SetCapacity(computeMaintenanceMemoryBudget(total))
		case "MetricsTracing":
			Settings.MetricsTracing = scm.ToBool(a[1])
		case "MetricsTracingInterval":
			Settings.MetricsTracingInterval = scm.ToInt(a[1])
		case "ShutdownDrainSeconds":
			Settings.ShutdownDrainSeconds = scm.ToInt(a[1])
		case "LogJIT":
			Settings.LogJIT = scm.ToBool(a[1])
			scm.JITLog = Settings.LogJIT
		case "ScanDebugging":
			Settings.ScanDebugging = scm.ToBool(a[1])
		case "ExplainWidth":
			Settings.ExplainWidth = scm.ToInt(a[1])
		case "JoinReorderDPBudget":
			Settings.JoinReorderDPBudget = scm.ToInt(a[1])
		case "ErrorQueryLog":
			Settings.ErrorQueryLog = scm.ToBool(a[1])
		case "MaxErrorQueryLog":
			Settings.MaxErrorQueryLog = scm.ToInt(a[1])
		case "PrintLog":
			Settings.PrintLog = scm.ToBool(a[1])
		case "MaxPrintLog":
			Settings.MaxPrintLog = scm.ToInt(a[1])
		default:
			panic("unknown setting: " + scm.String(a[0]))
		}
		return scm.NewBool(true)
	}
}

// MakePrintLogFunc returns a function that inserts a message into
// system_statistic.logs when PrintLog is enabled.  The returned function
// is safe to call from any goroutine.  Returns nil if the table does not
// exist.  The caller is responsible for wiring this into (print) / (time).
func MakePrintLogFunc() func(string) {
	return func(msg string) {
		if !Settings.PrintLog {
			return
		}
		db := GetDatabase("system_statistic")
		if db == nil {
			return
		}
		t := db.GetTable("logs")
		if t == nil {
			return
		}
		now := float64(time.Now().UnixNano()) / 1e9
		t.Insert(
			[]string{"datetime", "message"},
			[][]scm.Scmer{{scm.NewFloat(now), scm.NewString(msg)}},
			nil, scm.NewNil(), false, nil,
		)
	}
}

// GlobalCache is the singleton CacheManager for memory pressure management.
// Always exists as a struct; methods are no-ops until Init() is called.
var GlobalCache CacheManager

// totalMemoryBytes returns the memory available to this process. A cgroup-v2
// hard limit takes precedence over host RAM so percentage budgets remain safe
// in containers and services with MemoryMax configured.
func totalMemoryBytes() int64 {
	physical := physicalMemoryBytes()
	limit := cgroupMemoryLimitBytes()
	if limit > 0 && (physical <= 0 || limit < physical) {
		return limit
	}
	return physical
}

func physicalMemoryBytes() int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil {
					return kb * 1024
				}
			}
			break
		}
	}
	return 0
}

func cgroupMemoryLimitBytes() int64 {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0
	}
	var relative string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") {
			relative = strings.TrimPrefix(line, "0::")
			break
		}
	}
	if relative == "" {
		return 0
	}
	root := filepath.Clean("/sys/fs/cgroup")
	dir := filepath.Join(root, filepath.Clean("/"+relative))
	var limit int64
	for {
		value, readErr := os.ReadFile(filepath.Join(dir, "memory.max"))
		if readErr == nil {
			trimmed := strings.TrimSpace(string(value))
			if trimmed != "max" {
				candidate, parseErr := strconv.ParseInt(trimmed, 10, 64)
				if parseErr == nil && candidate > 0 && (limit == 0 || candidate < limit) {
					limit = candidate
				}
			}
		}
		if dir == root {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir || !strings.HasPrefix(parent, root) {
			break
		}
		dir = parent
	}
	return limit
}

func computeMemoryBudgets() (total, persisted int64) {
	totalRAM := totalMemoryBytes()

	// total budget
	if Settings.MaxRamBytes > 0 {
		total = Settings.MaxRamBytes
		if totalRAM > 0 && total > totalRAM {
			total = totalRAM
		}
	} else if totalRAM > 0 {
		pct := Settings.MaxRamPercent
		if pct == 0 {
			pct = 50
		}
		total = totalRAM * int64(pct) / 100
	}

	// persisted budget (shards + indexes)
	if Settings.MaxPersistBytes > 0 {
		persisted = Settings.MaxPersistBytes
	} else if totalRAM > 0 {
		pct := Settings.MaxPersistPercent
		if pct == 0 {
			pct = 30
		}
		persisted = totalRAM * int64(pct) / 100
	}

	return
}

func computeMaintenanceMemoryBudget(total int64) int64 {
	if Settings.MaintenanceRamBytes > 0 {
		if total > 0 && Settings.MaintenanceRamBytes > total {
			return total
		}
		return Settings.MaintenanceRamBytes
	}
	percent := Settings.MaintenanceRamPercent
	if percent <= 0 {
		percent = 50
	} else if percent > 100 {
		percent = 100
	}
	return total * int64(percent) / 100
}

// InitCacheManager initializes the global CacheManager. Call from InitSettings().
func InitCacheManager() {
	total, persisted := computeMemoryBudgets()
	GlobalMaintenanceRAMBudget.SetCapacity(computeMaintenanceMemoryBudget(total))
	if total > 0 || persisted > 0 {
		GlobalCache.Init(total, persisted, Settings.MinRamBytes)
		GlobalCache.SetShardRAMPercent(Settings.ShardRamPercent)
	}
	// Register persistent HTTP sessions in the cache so they are evicted after 30 min idle.
	scm.SetHTTPSessionAddHook(func(key string, ss *scm.SessionState) {
		GlobalCache.AddItemEx(
			key, 512, TypeCacheEntry,
			func(p any, _ *[numEvictableTypes]int64) bool {
				return GlobalCache.sessionEvictions.Evict(p.(string), ss)
			},
			func(p any) time.Time {
				return time.Unix(0, ss.LastUsedNano())
			},
			nil,
			5*time.Minute,  // minLifetime: keep session alive for at least 5 min under memory pressure
			30*time.Minute, // maxIdleTime: evict after 30 min of no requests
		)
	})
}
