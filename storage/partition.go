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

import "fmt"
import "sort"
import "sync"
import "time"
import "runtime"
import "strings"
import "sync/atomic"
import "encoding/json"
import "github.com/carli2/hybridsort"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/NonLockingReadMap"

const repartitionDrainTimeout = 30 * time.Second

// Bound newly created topology metadata and per-shard build work. Existing
// persisted topologies remain readable; only new repartitions use this limit.
const maxRepartitionShards = 4096

func checkedRepartitionShardCount(dimensions []shardDimension, limit int) (int, bool) {
	count := 1
	for _, dimension := range dimensions {
		if dimension.NumPartitions < 1 || dimension.NumPartitions > limit/count {
			return 0, false
		}
		count *= dimension.NumPartitions
	}
	return count, true
}

func repartitionShardTarget(rows uint, parallel bool) int {
	size := Settings.ShardSize
	if size == 0 {
		panic("ShardSize must be greater than zero for repartition")
	}
	quotient, remainder := rows/size, rows%size
	desired := maxRepartitionShards
	if quotient < uint(maxRepartitionShards/2) {
		desired = 1 + 2*int(quotient)
		if remainder >= size-remainder {
			desired++
		}
	}
	if parallel && rows > size {
		desired = max(desired, min(maxRepartitionShards, 2*runtime.NumCPU()))
	}
	return min(desired, maxRepartitionShards)
}

func scaledRepartitionCount(score int, scale float64) int {
	value := float64(score) * scale
	if value >= maxRepartitionShards {
		return maxRepartitionShards
	}
	if value < 1 {
		return 1
	}
	return int(value)
}

func repartitionScale(candidates []shardDimension, target int) float64 {
	// Scale zero is always a safe one-shard fallback, including scores near
	// MaxInt. Counts never truncate to zero and products never overflow.
	best, bestScale := target-1, 0.0
	scale := 0.01
	for _, candidate := range candidates {
		scale = min(scale, float64(target)/float64(candidate.NumPartitions))
	}
	for iter := 2; iter < 300; iter++ {
		count, valid := 1, true
		for _, candidate := range candidates {
			n := scaledRepartitionCount(candidate.NumPartitions, scale)
			if n > maxRepartitionShards/count {
				valid = false
				break
			}
			count *= n
		}
		deviation := count - target
		if valid {
			error := deviation
			if error < 0 {
				error = -error
			}
			if error < best {
				best, bestScale = error, scale
			}
		}
		if valid && deviation < 0 {
			scale *= 1.0 + 1.0/float64(iter)
		} else {
			scale *= 1.0 - 1.0/float64(iter)
		}
	}
	return bestScale
}

// balancePartitionHints shares the source's row-count budget between all group
// keys, using the same relative weighting as automatic repartitioning. Keep
// sampled boundaries rather than resampling the still-empty group cache.
func balancePartitionHints(dimensions []shardDimension, rows uint) []shardDimension {
	if Settings.PartitionMaxDimensions <= 0 {
		return nil
	}
	sort.SliceStable(dimensions, func(i, j int) bool {
		return dimensions[i].NumPartitions > dimensions[j].NumPartitions
	})
	if len(dimensions) > Settings.PartitionMaxDimensions {
		dimensions = dimensions[:Settings.PartitionMaxDimensions]
	}
	target := repartitionShardTarget(rows, false)
	if _, fits := checkedRepartitionShardCount(dimensions, target); fits {
		return dimensions
	}
	scale := repartitionScale(dimensions, target)
	balanced := make([]shardDimension, 0, len(dimensions))
	for _, dimension := range dimensions {
		n := min(dimension.NumPartitions, scaledRepartitionCount(dimension.NumPartitions, scale))
		if n <= 1 {
			continue
		}
		if dimension.Method != "" {
			dimension.NumPartitions = n
			balanced = append(balanced, dimension)
			continue
		}
		pivots := make([]scm.Scmer, n-1)
		for i := 1; i < n; i++ {
			pivots[i-1] = dimension.Pivots[i*dimension.NumPartitions/n-1]
		}
		balanced = append(balanced, shardDimension{Column: dimension.Column, NumPartitions: n, Pivots: pivots, Method: dimension.Method})
	}
	return balanced
}

// Method is persisted with the immutable dimension. Empty means the historical
// range layout. Hash method IDs permanently identify both normalization and
// hashing; changing their algorithm requires a new ID and repartitioning.
type shardDimension struct {
	Method        string `json:",omitempty"`
	Column        string
	NumPartitions int
	Pivots        []scm.Scmer // pivot semantics: a pivot is between two shards. shard[0] contains all values less than or equal pivot[0]; pivots are ordered from lowest to highest
}

func (d *shardDimension) UnmarshalJSON(data []byte) error {
	type declaration shardDimension
	var next declaration
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	if next.NumPartitions < 1 || !validPartitionDimension(shardDimension(next)) {
		return fmt.Errorf("invalid partition dimension %q: method %q, count %d", next.Column, next.Method, next.NumPartitions)
	}
	*d = shardDimension(next)
	return nil
}

// computes the index of a datapoint in PShards -> if item == pivot, sort left
func computeShardDimensionIndex(sd shardDimension, value scm.Scmer) int {
	if sd.Method == catalogPartitionMethod {
		return catalogPartitionIndex(sd, value)
	}
	if sd.Method != "" {
		hash, ok := partitionHash(sd.Method, value)
		if !ok {
			panic("value outside hash partition domain: " + sd.Column)
		}
		return int(hash % uint64(sd.NumPartitions))
	}
	min := 0                    // greater equal min
	max := sd.NumPartitions - 1 // smaller than max
	for min < max {
		pivot := (min + max - 1) / 2
		if scm.Less(sd.Pivots[pivot], value) {
			min = pivot + 1
		} else {
			max = pivot
		}
	}
	return min
}

func computeShardIndex(schema []shardDimension, values []scm.Scmer) (result int) {
	for i, sd := range schema {
		result = result*sd.NumPartitions + computeShardDimensionIndex(sd, values[i])
	}
	return // schema[0] has the highest stride; the last dimension is least significant
}

// runFanoutTasks executes a fanout without recursively multiplying worker
// pools. Transactions reserve at most half of their remaining budget. When
// only one worker is available, the caller performs the work directly without
// goroutines, channels, or wait groups.
func runFanoutTasks(currentTx *TxContext, taskCount int, task func(int, bool)) <-chan struct{} {
	if taskCount <= 0 {
		return nil
	}
	// This check must stay ahead of claimFanoutWorkers: point/range pruning to
	// one shard must not read, write, or invalidate the budget cache line.
	if taskCount == 1 {
		task(0, true)
		return nil
	}

	workers := runtime.GOMAXPROCS(0) / 2
	claimedWorkers := 0
	if currentTx != nil {
		claimedWorkers = currentTx.claimFanoutWorkers(taskCount)
		workers = claimedWorkers
	}
	if workers > taskCount {
		workers = taskCount
	}
	if workers < 2 {
		for i := 0; i < taskCount; i++ {
			task(i, true)
		}
		return nil
	}

	jobs := make(chan int, taskCount)
	doneCh := make(chan struct{})
	var remainingWorkers atomic.Int32
	remainingWorkers.Store(int32(workers))
	for i := 0; i < workers; i++ {
		go func() {
			defer func() {
				if remainingWorkers.Add(-1) == 0 {
					if currentTx != nil {
						currentTx.releaseFanoutWorkers(claimedWorkers)
					}
					close(doneCh)
				}
			}()
			for taskIndex := range jobs {
				task(taskIndex, false)
			}
		}()
	}
	for i := 0; i < taskCount; i++ {
		jobs <- i
	}
	close(jobs)
	return doneCh
}

func traceShardScanCallback(callback func(*storageShard, bool, any), shard *storageShard, solo bool, acquisitionFailure any) {
	scm.Trace.Duration(fmt.Sprintf("%p", shard), "shard", func() {
		callback(shard, solo, acquisitionFailure)
	})
}

// Acquisition failures belong to the query's result/error collector, just like
// scan failures. In particular, a cancelled load wait must never escape a
// fanout worker before the callback has installed its recovery handler.
func runAcquiredShardScan(currentTx *TxContext, topology *tableShardTopology, shard *storageShard, solo bool, policy *scanAccessRuntime, callback func(*storageShard, bool, any)) {
	var release ReadAccess
	var acquisitionFailure any
	func() {
		defer func() { acquisitionFailure = recover() }()
		release = shard.acquireReadForScan(currentTx, topology, policy)
		if release.shard != nil {
			shard = release.shard
		}
	}()
	defer release.Release()
	if scm.Trace == nil {
		callback(shard, solo, acquisitionFailure)
	} else {
		traceShardScanCallback(callback, shard, solo, acquisitionFailure)
	}
}

// runSingleShardScan keeps panic-safe resource release outside the topology
// retry loop. Defers inside that loop cannot be open-coded by Go and used to
// allocate a separate closure for every ordinary one-shard scan.
func runSingleShardScan(currentTx *TxContext, topology *tableShardTopology, shard *storageShard, policy *scanAccessRuntime, callback func(*storageShard, bool, any)) {
	defer topology.releaseOperation()
	defer shard.activeScanners.Add(-1)
	runAcquiredShardScan(currentTx, topology, shard, true, policy, callback)
}

// pinSingleShardForScan returns a registered authoritative shard only when the
// access resolves to exactly one shard. It deliberately avoids building the
// relevant-shard slice used by the fanout path, allowing concrete scan kernels
// to execute without an escaping callback frame.
func (t *table) pinSingleShardForScan(access scanAccess) (*tableShardTopology, *storageShard, bool) {
	input := access.columnInput
	if input.table == nil || input.table != t || input.topology == nil {
		panic("scan requires its admitted native input")
	}
	topology := input.topology
	shard, single := singleRelevantShard(topology.dimensions, access, topology.shards)
	if !single {
		return nil, nil, false
	}
	topology.operations.Add(1) // parent input retains this generation
	shard.activeScanners.Add(1)
	return topology, shard, true
}

func singleRelevantShard(schema []shardDimension, access scanAccess, shards []*storageShard) (*storageShard, bool) {
	var first *storageShard
	count := 0
	countRelevantShards(schema, access, shards, &first, &count)
	return first, count == 1
}

// Only ordered scalar boundaries define a partition interval. IN lists, LIKE
// patterns and other hook bindings need conservative topology selection even
// when the shard-level hook declines access.
func partitionBoundaryIsInterval(access scanAccess, i int) bool {
	analyzer := access.boundaryAnalyzer(i)
	return analyzer == nil || analyzer.IsSorted()
}

func countRelevantShards(schema []shardDimension, access scanAccess, shards []*storageShard, first **storageShard, count *int) {
	if *count > 1 {
		return
	}
	if len(schema) == 0 {
		for _, shard := range shards {
			if shard == nil {
				continue
			}
			if *count == 0 {
				*first = shard
			}
			*count = *count + 1
			if *count > 1 {
				return
			}
		}
		return
	}
	blockdim := 1
	for i := 1; i < len(schema); i++ {
		blockdim *= schema[i].NumPartitions
	}
	for boundaryIndex := 0; boundaryIndex < access.len(); boundaryIndex++ {
		if !partitionBoundaryIsInterval(access, boundaryIndex) {
			continue
		}
		if access.boundaryColumn(boundaryIndex) != schema[0].Column {
			continue
		}
		minimum, maximum, usable := partitionAccessInterval(schema[0], access, boundaryIndex)
		if !usable {
			continue
		}

		for partition := minimum; partition <= maximum; partition++ {
			countRelevantShards(schema[1:], access, shards[partition*blockdim:(partition+1)*blockdim], first, count)
		}
		return
	}
	for offset := 0; offset < len(shards); offset += blockdim {
		countRelevantShards(schema[1:], access, shards[offset:offset+blockdim], first, count)
	}
}

func runParallelShardScans(currentTx *TxContext, shards []*storageShard, topology *tableShardTopology, policy *scanAccessRuntime, callback func(*storageShard, bool, any)) <-chan struct{} {
	run := func(i int, _ bool) {
		shard := shards[i]
		defer topology.releaseOperation()
		defer shard.activeScanners.Add(-1)
		runAcquiredShardScan(currentTx, topology, shard, false, policy, callback)
	}
	// The sources are also possible destinations. Two workers of this
	// statement must not contend for each other's destination TryLock.
	// Keep every registration and deliver one result per registered shard.
	if policy != nil && policy.partitionMoves {
		for i := range shards {
			run(i, true)
		}
		return nil
	}
	return runFanoutTasks(currentTx, len(shards), run)
}

func (t *table) iterateShardsParallel(currentTx *TxContext, access scanAccess, prepare func(int), callback func(*storageShard, bool, any)) <-chan struct{} {
	// Keep shard acquisition outside physical scan callbacks. In clustered mode
	// this is the orchestration point that can choose a local SHARED copy or send
	// the whole shard-local scan pipeline to a remote holder; row readers must not
	// perform another resource acquisition from inside the callback.
	for {
		input := access.columnInput
		if input.table == nil || input.table != t || input.topology == nil {
			panic("scan requires its admitted native input")
		}
		topology := input.topology
		var relevant []*storageShard
		if topology.mode == ShardModeFree {
			relevant = topology.shards
			for _, shard := range relevant {
				if shard == nil {
					relevant = collectRelevantShards(nil, access, topology.shards)
					break
				}
			}
		} else {
			relevant = collectRelevantShards(topology.dimensions, access, topology.shards)
		}
		if len(relevant) == 0 {
			if prepare != nil {
				prepare(0)
			}
			return nil
		}

		// The admitted parent retains this immutable generation through all tasks.
		// Child pins keep existing task/drain ownership, including after DROP.
		for _, s := range relevant {
			topology.operations.Add(1) // parent input retains this generation
			s.activeScanners.Add(1)
		}

		// Result buffering must use this registered domain. Loading a separate
		// topology earlier can under-size the channel when INSERT adds a lane,
		// blocking a producer before the caller can collect any results.
		if prepare != nil {
			func() {
				prepared := false
				defer func() {
					if !prepared {
						for _, shard := range relevant {
							shard.activeScanners.Add(-1)
							topology.releaseOperation()
						}
					}
				}()
				prepare(len(relevant))
				prepared = true
			}()
		}

		if len(relevant) == 1 {
			runSingleShardScan(currentTx, topology, relevant[0], access.runtime, callback)
			return nil
		}
		return runParallelShardScans(currentTx, relevant, topology, access.runtime, callback)
	}
}

// acquireReadForScan obtains shard access unless this worker already owns the
// stronger write lock. Re-entering GetRead while holding shard.mu for a
// mutation would make its lazy-load checks deadlock on their own RLock.
func (s *storageShard) acquireReadForScan(currentTx *TxContext, topology *tableShardTopology, policy *scanAccessRuntime) ReadAccess {
	if s.hasWriteOwnerForTx(currentTx) {
		return ReadAccess{}
	}
	if policy != nil && policy.initializer != nil {
		write, _ := s.getWrite(currentTx, true, policy.initializer)
		return ReadAccess{shard: write.shard, mutation: &write}
	}
	if sharedClusterSource(s.t) && policy != nil && policy.mutation {
		if s.state() == COLD {
			activeNodeCluster().prepareLocalScan(s, currentTx, true)
		}
		write := s.GetWrite(currentTx)
		return ReadAccess{shard: write.shard, mutation: &write}
	}

	return s.getRead(currentTx, shardReadOptions{mayDelegate: true, scanTopology: topology})
}

func (s *storageShard) acquireSnapshotRead(currentTx *TxContext) ReadAccess {
	if s.hasWriteOwnerForTx(currentTx) {
		return ReadAccess{}
	}
	return s.getRead(currentTx, shardReadOptions{snapshot: true})
}

func collectRelevantShards(schema []shardDimension, access scanAccess, shards []*storageShard) []*storageShard {
	result := make([]*storageShard, 0, len(shards))
	collectRelevantShardsIndex(schema, access, shards, &result)
	return result
}

func partitionForValue(dimension shardDimension, value scm.Scmer) int {
	return sort.Search(len(dimension.Pivots), func(i int) bool {
		return !scm.Less(dimension.Pivots[i], value)
	})
}

func valueEqualsPivot(dimension shardDimension, partition int, value scm.Scmer) bool {
	return partition < len(dimension.Pivots) &&
		!scm.Less(value, dimension.Pivots[partition]) &&
		!scm.Less(dimension.Pivots[partition], value)
}

func collectRelevantShardsIndex(schema []shardDimension, access scanAccess, shards []*storageShard, result *[]*storageShard) {
	if len(schema) == 0 {
		for _, s := range shards {
			if s != nil {
				*result = append(*result, s)
			}
		}
		return
	}
	blockdim := 1 // shards[idx * blockdim:idx*blockdim+blockdim]
	for i := 1; i < len(schema); i++ {
		blockdim *= schema[i].NumPartitions
	}

	for boundaryIndex := 0; boundaryIndex < access.len(); boundaryIndex++ {
		if !partitionBoundaryIsInterval(access, boundaryIndex) {
			continue
		}
		if access.boundaryColumn(boundaryIndex) == schema[0].Column {
			min, max, usable := partitionAccessInterval(schema[0], access, boundaryIndex)
			if !usable {
				continue
			}

			for i := min; i <= max; i++ {
				collectRelevantShardsIndex(schema[1:], access, shards[i*blockdim:(i+1)*blockdim], result)
			}
			return // finish (don't run into next boundary, don't run into the all-loop)
		}
	}

	// else: no boundaries: iterate all
	for i := 0; i < len(shards); i += blockdim {
		collectRelevantShardsIndex(schema[1:], access, shards[i:i+blockdim], result)
	}
}

func (t *table) NewShardDimension(col string, n int) (result shardDimension) {
	result.Column = col
	if n < 1 {
		return // empty dimension
	}
	if n > maxRepartitionShards {
		panic(fmt.Sprintf("new partition dimension exceeds %d shard limit", maxRepartitionShards))
	}
	result.Pivots = make([]scm.Scmer, 0, n-1)

	// validate column exists in schema; if corrupted, abort loudly rather than proceeding
	hasCol := false
	for _, c := range t.Columns {
		if strings.EqualFold(c.Name, col) {
			hasCol = true
			col = c.Name // normalize to actual case
			break
		}
	}
	if !hasCol {
		panic("partition column does not exist: `" + t.schema.Name + "." + t.Name + "`.`" + col + "`")
	}

	// pivots are extracted from sampling
	shardlist := t.ActiveShards()
	pivotSamples := make([]scm.Scmer, 0, 2*len(shardlist))
	for _, s := range shardlist {
		if s == nil {
			continue
		}
		// Ensure shard and column are loaded. If metadata is corrupted, panic early
		// instead of proceeding with potentially destructive repartitioning.
		s.ensureLoaded()
		stor := s.getColumnStorageInput(col, false, s.initializedColumnInput(s.t.bindColumnInput(nil)), nil)
		// snapshot main_count without holding lock; guard indices and skip if inconsistent
		mc := s.main_count
		if mc > 0 {
			pivotSamples = append(pivotSamples, stor.GetValue(0))
		}
		if mc > 3 {
			pivotSamples = append(pivotSamples, stor.GetValue(mc-1))
		}
		for i := uint32(50); i < mc; i += 101 {
			pivotSamples = append(pivotSamples, stor.GetValue(i))
		}
	}
	if len(pivotSamples) == 0 {
		result.NumPartitions = 1
		return
	}

	// sort samplelist
	hybridsort.Slice(pivotSamples, func(i, j int) bool {
		return scm.Less(pivotSamples[i], pivotSamples[j])
	})
	// extract n-1 pivots
	for i := 1; i < n; i++ {
		sample := pivotSamples[(i*len(pivotSamples))/n]
		// only add new items
		if !sample.IsNil() && (len(result.Pivots) == 0 || scm.Less(result.Pivots[len(result.Pivots)-1], sample)) {
			result.Pivots = append(result.Pivots, sample)
		} else {
			// TODO: what if the sample is equal by chance?
		}
	}
	result.NumPartitions = len(result.Pivots) + 1

	return
}

// partitionHash is deterministic across processes, rebuilds and representations.
// UUIDs hash the 16 RFC bytes; signed integers hash their fixed little-endian
// two's-complement bytes. NULL has one bucket. There is no process-random seed.
func partitionHash(method string, value scm.Scmer) (uint64, bool) {
	if value.IsNil() {
		return 0, true
	}
	hash := uint64(14695981039346656037)
	switch method {
	case "hash-uuid-v1":
		id, err := scm.UUIDValue(value)
		if err != nil {
			return 0, false
		}
		for _, b := range id {
			hash = (hash ^ uint64(b)) * 1099511628211
		}
	case "hash-int-v1":
		if !value.IsInt() {
			return 0, false
		}
		n := uint64(value.Int())
		for range 8 {
			hash = (hash ^ uint64(byte(n))) * 1099511628211
			n >>= 8
		}
	default:
		return 0, false
	}
	// Avalanche fixed-width keys before selecting low modulo bits.
	hash ^= hash >> 30
	hash *= 0xbf58476d1ce4e5b9
	hash ^= hash >> 27
	hash *= 0x94d049bb133111eb
	return hash ^ (hash >> 31), true
}

func validPartitionDimension(d shardDimension) bool {
	if d.Method == catalogPartitionMethod {
		return len(d.Pivots) == d.NumPartitions
	}
	if d.Method == "" {
		return len(d.Pivots) == d.NumPartitions-1
	}
	return (d.Method == "hash-uuid-v1" || d.Method == "hash-int-v1") && len(d.Pivots) == 0
}

func partitionAccessInterval(d shardDimension, access scanAccess, i int) (minimum, maximum int, usable bool) {
	lower, upper := access.boundValue(i, false), access.boundValue(i, true)
	if d.Method == catalogPartitionMethod {
		// Database names prune only on equality; the case-folded interval
		// keeps the pruning valid under case-insensitive collations.
		if access.boundaryAnalyzer(i) != EqualMatcher &&
			(lower.IsNil() || upper.IsNil() || !access.boundaryLowerInclusive(i) || !access.boundaryUpperInclusive(i) || !boundaryValueEqual(lower, upper)) {
			return 0, 0, false
		}
		if !lower.IsString() {
			return 0, 0, false
		}
		minimum, maximum = catalogPartitionInterval(d, lower)
		return minimum, maximum, true
	}
	if d.Method != "" {
		// A hash bucket says nothing about ranges or ordering. Numeric coercion
		// outside the immutable domain also scans all buckets conservatively.
		if access.boundaryAnalyzer(i) != EqualMatcher &&
			(lower.IsNil() || upper.IsNil() || !access.boundaryLowerInclusive(i) || !access.boundaryUpperInclusive(i) || !boundaryValueEqual(lower, upper)) {
			return 0, 0, false
		}
		hash, ok := partitionHash(d.Method, lower)
		if !ok {
			return 0, 0, false
		}
		bucket := int(hash % uint64(d.NumPartitions))
		return bucket, bucket, true
	}
	maximum = d.NumPartitions - 1
	if !lower.IsNil() {
		minimum = partitionForValue(d, lower)
		if !access.boundaryLowerInclusive(i) && valueEqualsPivot(d, minimum, lower) {
			minimum++
		}
	}
	if !upper.IsNil() {
		maximum = partitionForValue(d, upper)
	}
	return minimum, maximum, true
}

// Rebuild chooses a method independently for every weighted column. Equality
// probes and UNIQUE batches contribute point demand; ordered/range access adds
// range demand. Hashing is considered only for exact, stable value domains.
// Existing range hints returned by shardcolumn never change interpretation.
func (t *table) preferredShardDimension(name string, n int) shardDimension {
	for _, c := range t.columnDeclarations() {
		if c.Name != name {
			continue
		}
		method := ""
		switch strings.ToUpper(c.Typ) {
		case "UUID", "UNIQUEIDENTIFIER":
			method = "hash-uuid-v1"
		case "INT", "INTEGER", "BIGINT", "SMALLINT", "MEDIUMINT", "TINYINT":
			method = "hash-int-v1"
		}
		ranges := c.partitioningRangeTraffic.Load()
		points := max(int64(0), c.partitioningTraffic.Load()-ranges)
		// A restart/checkpoint supplies weights but no fresh access mix. Keep
		// the published method until observations justify changing it.
		if n > 1 && points == 0 && ranges == 0 {
			for _, old := range t.activeTopology().dimensions {
				if old.Column == name && old.Method != "" && old.Method == method {
					return shardDimension{Column: name, NumPartitions: n, Method: method}
				}
			}
		}
		// Range demand pays for every hash bucket; equality on generated keys
		// benefits from spreading the writers rather than one append frontier.
		writers := int64(max(2, min(runtime.GOMAXPROCS(0), n)))
		rangeWork := float64(ranges) + float64(points)*float64(writers)
		hashWork := float64(ranges)*float64(n) + float64(points)
		if method != "" && n > 1 && points > 0 && hashWork < rangeWork {
			return shardDimension{Column: name, NumPartitions: n, Method: method}
		}
		break
	}
	return t.NewShardDimension(name, n)
}

type uintrange struct {
	min, max uint
}

type partitioningSet struct {
	shardid int
	items   map[int][]uint // TODO: use uintrange instead, so we don't need so much allocations
}

type shardPartitionSnapshot struct {
	deletions NonLockingReadMap.NonBlockingBitMap
	inserts   []scm.Scmer
	mainCount uint32
	mainCols  []ColumnStorage
	deltaCols []int
}

func (s *storageShard) snapshotPartitionState(schema []shardDimension) shardPartitionSnapshot {
	snap := shardPartitionSnapshot{
		mainCols:  make([]ColumnStorage, len(schema)),
		deltaCols: make([]int, len(schema)),
	}
	s.mu.RLock()
	snap.deletions = s.deletions.Copy()
	snap.inserts = append([]scm.Scmer(nil), s.deltaRows()...)
	snap.mainCount = s.main_count
	for i, sd := range schema {
		snap.mainCols[i], _ = s.columns[sd.Column]
		snap.deltaCols[i], _ = s.deltaColumns[sd.Column]
	}
	s.mu.RUnlock()
	return snap
}

func (snap shardPartitionSnapshot) count() uint64 {
	return uint64(snap.mainCount) + uint64(len(snap.inserts)) - uint64(snap.deletions.Count())
}

// partitionMainRows assigns each surviving (non-deleted) row of main storage
// in [0,mainCount) to a target shard. Deletion is a data-independent skip, so
// it is checked once up front to build the surviving recid list; each
// dimension column is then read for the whole batch via one GetValueMulti
// call instead of one GetValue per row per column.
func partitionMainRows(schema []shardDimension, mainCount uint32, deletions *NonLockingReadMap.NonBlockingBitMap, mainCols []ColumnStorage, result map[int][]uint32) {
	surviving := make([]uint32, 0, mainCount)
	for idx := uint32(0); idx < mainCount; idx++ {
		if !deletions.Get(uint(idx)) {
			surviving = append(surviving, idx)
		}
	}
	if len(surviving) == 0 {
		return
	}
	colValues := make([][]scm.Scmer, len(schema))
	for i, cs := range mainCols {
		colValues[i] = make([]scm.Scmer, len(surviving))
		cs.GetValueMulti(surviving, colValues[i], 1)
	}
	values := make([]scm.Scmer, len(schema))
	for row, idx := range surviving {
		for i := range schema {
			values[i] = colValues[i][row]
		}
		shardnum := computeShardIndex(schema, values)
		result[shardnum] = append(result[shardnum], idx)
	}
}

func (snap shardPartitionSnapshot) partition(schema []shardDimension) (result map[int][]uint32) {
	result = make(map[int][]uint32)
	values := make([]scm.Scmer, len(schema))

	partitionMainRows(schema, snap.mainCount, &snap.deletions, snap.mainCols, result)

	for idx, entry := range snap.inserts {
		recid := snap.mainCount + uint32(idx)
		if snap.deletions.Get(uint(recid)) {
			continue
		}
		row := entry.Slice()
		for i, colIdx := range snap.deltaCols {
			values[i] = row[colIdx]
		}
		shardnum := computeShardIndex(schema, values)
		result[shardnum] = append(result[shardnum], recid)
	}

	return
}

func (t *table) proposerepartition(maincount uint) (shardCandidates []shardDimension, shouldChange bool) { // this happens inside t.mu.Lock()
	// reevaluate partitioning schema
	for _, c := range t.Columns {
		if score := c.PartitioningScore + int(c.partitioningTraffic.Load()); score > 0 {
			shardCandidates = append(shardCandidates, shardDimension{Column: c.Name, NumPartitions: score})
		}
	}
	if len(shardCandidates) == 0 || Settings.PartitionMaxDimensions <= 0 {
		return nil, true
	}

	// sort for highest ranking column
	hybridsort.Slice(shardCandidates, func(i, j int) bool { // Less
		return shardCandidates[i].NumPartitions > shardCandidates[j].NumPartitions
	})
	// prune shard candidates to max dimensions
	if len(shardCandidates) > Settings.PartitionMaxDimensions {
		shardCandidates = shardCandidates[:Settings.PartitionMaxDimensions]
	}
	// algorithm from the paper
	bestSf := repartitionScale(shardCandidates, repartitionShardTarget(maincount, false))
	for i, sc := range shardCandidates {
		shardCandidates[i] = t.preferredShardDimension(sc.Column, scaledRepartitionCount(sc.NumPartitions, bestSf))
	}
	// remove empty dimensions
	for len(shardCandidates) > 0 && shardCandidates[len(shardCandidates)-1].NumPartitions <= 1 {
		shardCandidates = shardCandidates[:len(shardCandidates)-1]
	}
	if len(shardCandidates) == 0 {
		return
	}

	// check if we should change partitioning schema already
	if len(shardCandidates) != len(t.PDimensions) {
		shouldChange = true
	} else {
		totalShards1, _ := checkedRepartitionShardCount(shardCandidates, maxRepartitionShards)
		totalShards2, oldBounded := checkedRepartitionShardCount(t.PDimensions, 2*maxRepartitionShards)
		if !oldBounded {
			shouldChange = true
		}
		for i, sc := range shardCandidates {
			if sc.Column != t.PDimensions[i].Column || sc.Method != t.PDimensions[i].Method {
				shouldChange = true
			}
		}
		// deviation of >50% of shardsize
		if oldBounded && (2*totalShards1 > 3*totalShards2 || 2*totalShards2 > 3*totalShards1) {
			shouldChange = true
		}
	}
	return // the caller will evaluate shouldChange and shardCandidates
}

// repartition implements lock-free repartitioning with dual-write to prevent
// data loss. During repartition, concurrent inserts/updates/deletes are forwarded
// to both the old and new shard sets via repartitionDualWriteActive dual-write.
//
// Phases:
//
//	A. Prepare PShards (before releasing any locks)
//	B. Snapshot + activate dual-write atomically (under t.mu)
//	C. Build main storage (no locks held — long phase)
//	C½. Build translation map for DELETE dual-write
//	D. Install main storage + Delta shift (brief Lock per new shard)
//	F. Durably publish the new topology
//	G. Retire the old generation after its users drain
//
// This function is called WITHOUT t.mu held (t.mu is released by the caller
// before invoking repartition). It manages its own shard-level locking.
// maintenanceMu is already held and maintenanceKind is set to 2 by the caller.
func (t *table) repartition(shardCandidates []shardDimension) {
	maintenanceLease := GlobalMaintenanceRAMBudget.Acquire(estimateTableMaintenanceBytes(t))
	defer maintenanceLease.Release()
	t.schema.persistenceLifecycle.RLock()
	defer t.schema.persistenceLifecycle.RUnlock()
	t.ddlMu.RLock()
	defer t.ddlMu.RUnlock()
	t.repartitionDDLReadLocked(shardCandidates, maintenanceLease)
}

func (t *table) repartitionDDLReadLocked(shardCandidates []shardDimension, maintenanceLease *RAMLease) {
	columnInput := t.bindColumnInput(nil)
	definitionHeld := !t.isEphemeralQueryTable()
	if definitionHeld {
		t.schema.definitionMu.RLock()
	}
	defer func() {
		if definitionHeld {
			t.schema.definitionMu.RUnlock()
		}
	}()
	// The caller owns maintenanceMu for this handoff. Existing PShards may
	// be the accepted source layout, including during a later repartition.
	preflightComplete := false
	defer func() {
		if !preflightComplete {
			if failure := recover(); failure != nil {
				t.mu.Lock()
				t.maintenanceKind = 0
				t.mu.Unlock()
				t.maintenanceMu.Unlock()
				panic(failure)
			}
		}
	}()

	// If no shard candidates, fall back to parallel sharding based on data size
	if len(shardCandidates) == 0 {
		totalRows := uint(0)
		shards := t.ActiveShards()
		for _, s := range shards {
			if s != nil {
				totalRows += uint(s.Count())
			}
		}
		desiredShards := repartitionShardTarget(totalRows, true)
		if desiredShards > 1 && len(t.Columns) > 0 {
			shardCandidates = []shardDimension{t.NewShardDimension(t.Columns[0].Name, desiredShards)}
		}
	}

	totalShards, valid := checkedRepartitionShardCount(shardCandidates, maxRepartitionShards)
	for _, sc := range shardCandidates {
		valid = valid && validPartitionDimension(sc)
	}
	if !valid {
		// Reject before loading columns, allocating shard arrays or enabling
		// dual-write. The caller transferred its maintenance claim to us.
		panic(fmt.Sprintf("new repartition topology is invalid or exceeds %d shards", maxRepartitionShards))
	}
	preflightComplete = true

	fmt.Println("repartitioning", t.Name, "by", shardCandidates, "into", totalShards, "shards")
	start := time.Now()

	t.mu.Lock()
	oldTopology := t.activeTopology()
	oldshards := append([]*storageShard(nil), oldTopology.shards...)
	oldShardMode := t.ShardMode
	oldFreeShards := append([]*storageShard(nil), t.Shards...)
	oldPartitionShards := append([]*storageShard(nil), t.PShards...)
	oldPartitionDimensions := append([]shardDimension(nil), t.PDimensions...)
	oldSchemaTopology := t.schemaTopology.Load()
	t.mu.Unlock()

	// Eagerly load all shard data before taking any locks for partitioning.
	for _, s := range oldshards {
		if s == nil {
			continue
		}
		s.ensureLoaded()
		s.mu.Lock()
		for _, sd := range shardCandidates {
			if _, ok := s.columns[sd.Column]; ok {
				s.ensureColumnLoaded(sd.Column, true, nil)
			}
		}
		for _, col := range t.Columns {
			if _, ok := s.columns[col.Name]; ok {
				s.ensureColumnLoaded(col.Name, true, nil)
			}
		}
		s.ensureMainCount(true, nil)
		s.mu.Unlock()
	}

	// ── Phase A: Prepare PShards and activate dual-write ──
	inheritedIndexes := snapshotRepartitionIndexes(oldshards)
	// Create empty new shards and set repartitionActive BEFORE releasing locks,
	// so concurrent writes are forwarded to both shard sets.
	newshards := make([]*storageShard, totalShards)
	for i := range newshards {
		newshards[i] = NewShard(t)
		newshards[i].setState(WRITE) // live shard, not cold
		if t.PersistencyMode == Safe || t.PersistencyMode == Logged {
			newshards[i].logfile = t.schema.persistence.OpenLog(newshards[i].uuid.String())
		}
	}
	abortRepartition := func() {
		t.mu.Lock()
		t.ShardMode = oldShardMode
		t.Shards = oldFreeShards
		t.PShards = oldPartitionShards
		t.PDimensions = oldPartitionDimensions
		t.schemaTopology.Store(oldSchemaTopology)
		t.maintenanceKind = 0
		t.repartitionDualWriteActive.Store(false)
		t.repartitionSources.Store(nil)
		t.mu.Unlock()
		t.clearRepartitionTranslation()
		t.repartitionPendingMu.Lock()
		t.repartitionPendingDels = nil
		t.repartitionPendingSourceDels = nil
		t.repartitionPendingMu.Unlock()
		t.maintenanceMu.Unlock()
		for _, shard := range newshards {
			discardUnpublishedShard(shard)
		}
	}
	// maintenanceKind was already set to 2 by the caller (db.rebuild or
	// beginManualRepartition) under maintenanceMu.
	// From this point, all concurrent inserts/updates go to BOTH shard sets.

	// ── Phase B: Snapshot under t.mu, partition off-lock ──
	// Hold t.mu only while taking cheap per-shard snapshots and enabling
	// dual-write. The expensive partition scan runs on the immutable snapshots
	// afterwards, so INSERTs are blocked only for the narrow publication window.
	snapshots := make([]shardPartitionSnapshot, len(oldshards))
	datasetids := make([][][]uint32, totalShards) // newshard -> oldshard -> []rowIdx
	total_count := uint64(0)
	t.mu.Lock()
	t.PShards = newshards
	t.PDimensions = shardCandidates
	for si, s := range oldshards {
		snapshots[si] = s.snapshotPartitionState(shardCandidates)
	}
	sourceSet := &repartitionSourceSet{
		shards: append([]*storageShard(nil), oldshards...),
		set:    make(map[*storageShard]struct{}, len(oldshards)),
	}
	for _, shard := range oldshards {
		sourceSet.set[shard] = struct{}{}
	}
	t.repartitionSources.Store(sourceSet)
	t.setRepartitionTranslationMap(make(map[*storageShard]map[uint32]translatedRecid))
	t.repartitionDualWriteActive.Store(true)
	t.mu.Unlock()

	for si, snap := range snapshots {
		total_count += snap.count()
		for idx, items := range snap.partition(shardCandidates) {
			if datasetids[idx] == nil {
				datasetids[idx] = make([][]uint32, len(oldshards))
			}
			datasetids[idx][si] = items
		}
	}
	// Build the snapshot portion of the translation map once the partition scan
	// is done. Concurrent Phase-C dual-writes extend the same map with delta rows.
	translationMap := make(map[*storageShard]map[uint32]translatedRecid)
	for nsi, items := range datasetids {
		if items == nil {
			continue
		}
		for si, oldItems := range items {
			if len(oldItems) == 0 {
				continue
			}
			shard := oldshards[si]
			if translationMap[shard] == nil {
				translationMap[shard] = make(map[uint32]translatedRecid)
			}
			// Compute offset: rows from previous old shards in this PShard
			offset := uint32(0)
			for prevSi := 0; prevSi < si; prevSi++ {
				offset += uint32(len(items[prevSi]))
			}
			for localIdx, oldRecid := range oldItems {
				translationMap[shard][oldRecid] = translatedRecid{
					pshardIdx: nsi,
					newRecid:  offset + uint32(localIdx),
					inDelta:   false,
				}
			}
		}
	}
	t.mergeRepartitionTranslations(translationMap)
	t.resolvePendingRepartitionSourceDeletes()

	// ── Phase C: Build main storage (no locks held — long phase) ──
	// Build column storage into temporary per-shard maps. We must NOT touch
	// the shard's main_count or columns while dual-write inserts are running
	// concurrently (they read main_count under the shard lock to compute recids).
	type builtShardData struct {
		columns   map[string]ColumnStorage
		mainCount uint32
	}
	builtData := make([]builtShardData, len(newshards))

	fmt.Println("moving data from", t.Name, len(oldshards), "into", totalShards, "shards")
	var done sync.WaitGroup
	var buildErrMu sync.Mutex
	var buildErrors []any
	done.Add(totalShards)
	workers := runtime.NumCPU() / 2
	if workers < 1 {
		workers = 1
	}
	workerRights := make(chan struct{}, workers)
	for si := range newshards {
		shardRows := int64(0)
		for _, items := range datasetids[si] {
			shardRows += int64(len(items))
		}
		workerRights <- struct{}{}
		shardLease := maintenanceLease.Acquire(estimateShardMaintenanceBytes(maintenanceLease.Capacity(), shardRows, int64(total_count)))
		go func(si int, shardLease *RAMLease) {
			defer func() { <-workerRights }()
			defer shardLease.Release()
			defer func() {
				if r := recover(); r != nil {
					fmt.Println("error: repartition shard build failed for", t.schema.Name+".", t.Name, "shard", si, ":", r)
					buildErrMu.Lock()
					buildErrors = append(buildErrors, r)
					buildErrMu.Unlock()
				}
				done.Done()
			}()
			s := newshards[si]
			built := &builtData[si]
			built.columns = make(map[string]ColumnStorage)
			// Count main rows for this new shard
			mainCount := uint32(0)
			for _, items := range datasetids[si] {
				mainCount += uint32(len(items))
			}
			built.mainCount = mainCount
			// Allocate column storage and build
			values := make([]scm.Scmer, mainCount)
			for _, col := range t.Columns {
				// Check if ANY old shard has a StorageComputeProxy for this column.
				// If so, port the proxy (computor + validMask) instead of evaluating values.
				var proxyTemplate *StorageComputeProxy
				for _, os := range oldshards {
					os.mu.RLock()
					if cs, ok := os.columns[col.Name]; ok {
						if p, ok := cs.(*StorageComputeProxy); ok {
							proxyTemplate = p
							os.mu.RUnlock()
							break
						}
					}
					os.mu.RUnlock()
				}

				if proxyTemplate != nil {
					// Port StorageComputeProxy: create new proxy for this PShard,
					// copy valid values and validMask, leave invalid rows for lazy recompute.
					newProxy := &StorageComputeProxy{
						delta:     make(map[uint32]scm.Scmer),
						computor:  proxyTemplate.computor,
						inputCols: proxyTemplate.inputCols,
						shard:     s, // back-reference to new PShard
						colName:   proxyTemplate.colName,
						count:     mainCount,
						isOrdered: proxyTemplate.isOrdered,
					}
					// Port values and validMask from old shards
					var newIdx uint32
					for s2id, items := range datasetids[si] {
						oldShard := oldshards[s2id]
						oldShard.mu.RLock()
						oldProxy, isProxy := oldShard.columns[col.Name].(*StorageComputeProxy)
						if !isProxy {
							// Old shard has plain storage for this column — read values directly
							func() {
								defer oldShard.mu.RUnlock()
								reader := oldShard.ColumnReaderTx(nil, col.Name, true, ReadAuto, columnInput).GetValue
								for _, item := range items {
									val := reader(uint32(item))
									newProxy.setDeltaValueLocked(newIdx, val)
									newProxy.validMask.AtomicSet(uint(newIdx), true)
									newIdx++
								}
							}()
						} else {
							oldShard.mu.RUnlock()
							oldRowIDs := make([]uint32, len(items))
							for i, item := range items {
								oldRowIDs[i] = uint32(item)
							}
							newIdx = appendComputeProxyRows(newProxy, oldProxy, oldRowIDs, newIdx)
						}
					}
					built.columns[col.Name] = newProxy
					// Compute proxies are not serialized to disk
				} else {
					// Normal column: read values and compress
					var i uint32
					for s2id, items := range datasetids[si] {
						oldShard := oldshards[s2id]
						func() {
							oldShard.mu.RLock()
							defer oldShard.mu.RUnlock()
							reader := oldShard.ColumnReaderTx(nil, col.Name, true, ReadAuto, columnInput).GetValue
							for _, item := range items {
								values[i] = reader(uint32(item))
								i++
							}
						}()
					}
					// Compress into optimal storage format
					var newcol ColumnStorage = new(StorageSCMER)
					for {
						newcol.prepare()
						for j, v := range values {
							newcol.scan(uint32(j), v)
						}
						newcol2 := newcol.proposeCompression(uint32(i))
						if newcol2 == nil {
							break
						}
						newcol = newcol2
					}
					if blob, ok := newcol.(*OverlayBlob); ok {
						blob.schema = s.t.schema
					}
					// TODO: when source column is OverlayBlob, shuffle raw
					// compressed blob data without decompressing+recompressing.
					// Copy hash references and blob files directly to avoid
					// the gzip round-trip during repartition.
					newcol.init(uint32(mainCount))
					for j, v := range values {
						newcol.build(uint32(j), v)
					}
					newcol.finish()
					// Store in temporary map (NOT on shard — shard is live for dual-write)
					built.columns[col.Name] = newcol
					// Write to disk
					if s.t.PersistencyMode != Memory {
						f := s.home().persistence.WriteColumn(s.uuid.String(), col.Name)
						newcol.Serialize(f)
						finishColumnWrite(f, s.t.PersistencyMode == Safe)
					}
				}
			}
		}(si, shardLease)
		fmt.Println("rebuild", t.Name, si+1, "/", len(newshards))
	}
	done.Wait()
	if len(buildErrors) > 0 {
		err := buildErrors[0]
		abortRepartition()
		panic(err)
	}

	// ── Phase D: Install main storage + Delta shift ──
	// Under the shard lock, install the built columns and main_count, then
	// shift all dual-write delta storage. During Phase C, all dual-write
	// inserts used main_count=0, so their recids are in [0, deltaLen).
	// After installing main_count=N, they need to be shifted to [N, N+deltaLen).
	for si, s := range newshards {
		s.mu.Lock()
		built := builtData[si]
		mainN := built.mainCount
		// Install built column storage
		for name, col := range built.columns {
			s.columns[name] = col
		}
		// Install main_count — from this point, new inserts get correct recids
		s.main_count = uint32(mainN)
		s.plannerMainRows.Store(uint32(mainN))
		deltaLen := len(s.deltaRows())
		if deltaLen > 0 {
			// Shift deletion bitmap: bits in [0, deltaLen) move to [mainN, mainN+deltaLen).
			// Translation-mapped DELETE dual-writes may have set bits in [0, mainN)
			// during Phase C. Collect those first, clear the entire [0, deltaLen+mainN)
			// range carefully, shift delta bits, then re-apply main-storage deletions.
			//
			// Simpler approach: snapshot delta-range bits, clear them, shift.
			// Then re-apply any main-storage deletion bits from the pendingMainDels
			// list (collected by dualWriteDelete via repartitionPendingDels).
			deltaDels := make([]bool, deltaLen)
			for i := 0; i < deltaLen; i++ {
				if s.deletions.Get(uint(i)) {
					deltaDels[i] = true
					s.deletions.Set(uint(i), false)
				}
			}
			for i := 0; i < deltaLen; i++ {
				if deltaDels[i] {
					s.deletions.Set(uint(uint32(mainN)+uint32(i)), true)
				}
			}
			// Shift delta btree indexes
			for _, index := range s.Indexes {
				func() {
					index.mu.Lock()
					defer index.mu.Unlock()
					state := index.baseState
					if state == nil || state.deltaBtree == nil {
						return
					}
					// This staging shard is still unpublished. Shift its delta
					// IDs while retaining one state across concurrent eviction.
					items := make([]indexPair, 0, state.deltaBtree.Len())
					state.deltaBtree.Ascend(func(item indexPair) bool {
						item.itemid += int(mainN)
						items = append(items, item)
						return true
					})
					state.deltaBtree.Clear(false)
					for _, item := range items {
						state.deltaBtree.ReplaceOrInsert(item)
					}
				}()
			}
		}
		// Staging inserts were assigned recids while main_count was still zero.
		// Rebuild their unpublished WAL after the main prefix is installed so a
		// restart observes the same shifted recids as the live shard.
		if t.PersistencyMode == Safe || t.PersistencyMode == Logged {
			if s.logfile != nil {
				s.logfile.Close()
			}
			t.schema.persistence.RemoveLog(s.uuid.String())
			s.logfile = t.schema.persistence.OpenLog(s.uuid.String())
			if len(s.deltaRows()) > 0 {
				columns, values := s.materializedInsertedRowsLocked(0)
				s.logfile.Write(LogEntryInsert{cols: columns, values: values})
				for i := range s.deltaRows() {
					recid := s.main_count + uint32(i)
					if s.deletions.Get(uint(recid)) {
						s.logfile.Write(LogEntryDelete{idx: recid})
					}
				}
			}
			if t.PersistencyMode == Safe {
				s.logfile.Flush(true)
			}
		}
		s.mu.Unlock()
	}
	mainCounts := make([]uint32, len(newshards))
	for i, built := range builtData {
		mainCounts[i] = built.mainCount
	}
	// Blob ownership belongs to the unpublished shard generation. Persist its
	// manifest before schema.json can make that generation authoritative.
	for _, shard := range newshards {
		writeBlobManifest(shard)
	}
	applyPendingDeletes := func() int {
		t.repartitionPendingMu.Lock()
		pending := t.repartitionPendingDels
		t.repartitionPendingDels = nil
		t.repartitionPendingMu.Unlock()
		for _, tr := range pending {
			ps := newshards[tr.pshardIdx]
			recid := tr.newRecid
			if tr.inDelta {
				recid += mainCounts[tr.pshardIdx]
			}
			ps.mu.Lock()
			wasDeleted := ps.deletions.Get(uint(recid))
			ps.deletions.Set(uint(recid), true)
			if !wasDeleted {
				ps.logVisibilityChangeLocked(recid, true, "")
			}
			ps.mu.Unlock()
			if !wasDeleted && t.PersistencyMode == Safe && ps.logfile != nil {
				ps.logfile.Flush(true)
			}
		}
		return len(pending)
	}
	t.shiftDeltaRepartitionTranslations(mainCounts)
	t.resolvePendingRepartitionSourceDeletes()

	// Apply pending main-storage deletions that were buffered during Phase C.
	totalPending := 0
	for {
		t.repartitionPendingMu.Lock()
		pending := t.repartitionPendingDels
		t.repartitionPendingDels = nil
		t.repartitionPendingMu.Unlock()
		if len(pending) == 0 {
			break
		}
		totalPending += len(pending)
		t.repartitionPendingMu.Lock()
		t.repartitionPendingDels = append(t.repartitionPendingDels, pending...)
		t.repartitionPendingMu.Unlock()
		applyPendingDeletes()
	}
	if totalPending > 0 {
		fmt.Println("repartition: applied", totalPending, "pending deletions after Phase D")
	}
	// Main and staging-delta RecIDs are final. Construct generation-local index
	// permutations before publication; repartition preserves source row order,
	// so inherited indexes must never claim Native physical ordering.
	var indexBuildPanic any
	func() {
		defer func() { indexBuildPanic = recover() }()
		for _, shard := range newshards {
			rebuildRepartitionIndexes(inheritedIndexes, shard)
		}
	}()
	if indexBuildPanic != nil {
		abortRepartition()
		panic(indexBuildPanic)
	}

	// ── Phase F: Durable publication + topology flip ──
	// Keep the old immutable topology authoritative while schema.json is being
	// committed. Source writes remain synchronous old→new forwards. Locking the
	// old shards only for this short commit boundary prevents a writer from
	// completing between the final catch-up and durable metadata publication.
	startDeadline := time.Now().Add(repartitionDrainTimeout)
	waitWithDeadline := func(step string, cond func() bool) {
		for !cond() {
			if time.Now().After(startDeadline) {
				panic(fmt.Sprintf("repartition %s timed out after %s while %s", t.Name, repartitionDrainTimeout, step))
			}
			runtime.Gosched()
		}
	}

	lockAllOldShards := func() []*storageShard {
		locked := make([]*storageShard, 0, len(oldshards))
		for _, shard := range oldshards {
			if shard == nil {
				continue
			}
			if !shard.mu.TryLock() {
				for i := len(locked) - 1; i >= 0; i-- {
					locked[i].mu.Unlock()
				}
				return nil
			}
			locked = append(locked, shard)
		}
		return locked
	}

	var oldshardsLocked []*storageShard
	for {
		waitWithDeadline("draining shard transactions before phase F lock acquisition", func() bool {
			for _, shard := range oldshards {
				if shard == nil {
					continue
				}
				if shard.activeTransactions.Load() > 0 {
					return false
				}
			}
			return true
		})
		locked := lockAllOldShards()
		if locked == nil {
			if time.Now().After(startDeadline) {
				panic(fmt.Sprintf("repartition %s timed out after %s while acquiring phase F old-shard locks", t.Name, repartitionDrainTimeout))
			}
			runtime.Gosched()
			continue
		}
		active := false
		for _, shard := range oldshards {
			if shard == nil {
				continue
			}
			if shard.activeTransactions.Load() > 0 {
				active = true
				break
			}
		}
		if !active {
			oldshardsLocked = locked
			break
		}
		for i := len(locked); i > 0; i-- {
			locked[i-1].mu.Unlock()
		}
	}
	// With source writers stopped, every completed pre-publication delete must
	// now have a translation and be durable in the new generation.
	t.resolvePendingRepartitionSourceDeletes()
	t.repartitionPendingMu.Lock()
	unresolvedBeforePublication := len(t.repartitionPendingSourceDels)
	t.repartitionPendingMu.Unlock()
	if unresolvedBeforePublication != 0 {
		for i := len(oldshardsLocked) - 1; i >= 0; i-- {
			oldshardsLocked[i].mu.Unlock()
		}
		abortRepartition()
		panic(fmt.Sprintf("repartition cannot publish %s: %d source deletes have no target translation", t.Name, unresolvedBeforePublication))
	}
	applyPendingDeletes()
	t.mu.Lock()
	t.PShards = newshards
	t.PDimensions = shardCandidates
	t.ShardMode = ShardModePartition
	t.Shards = nil
	t.publishSchemaTopology(ShardModePartition, newshards, shardCandidates)
	t.mu.Unlock()
	var savePanic any
	func() {
		defer func() { savePanic = recover() }()
		t.schema.save(nil, nil, t)
	}()
	if savePanic != nil {
		for i := len(oldshardsLocked) - 1; i >= 0; i-- {
			oldshardsLocked[i].mu.Unlock()
		}
		abortRepartition()
		panic(savePanic)
	}
	t.mu.Lock()
	t.publishTopologyLocked()
	t.mu.Unlock()
	for i := len(oldshardsLocked) - 1; i >= 0; i-- {
		oldshardsLocked[i].mu.Unlock()
	}
	for _, shard := range newshards {
		indexes := func() []*StorageIndex {
			release := shard.GetRead(nil, false)
			shard = release.shard
			defer release.Release()
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			return append([]*StorageIndex(nil), shard.indexDirectorySnapshot()...)
		}()
		for _, index := range indexes {
			GlobalCache.AddItem(index, int64(index.ComputeSize()), TypeIndex, indexCleanup, indexLastUsed, indexGetScore)
		}
	}

	finishRetirement := func() {
		if !t.isEphemeralQueryTable() {
			defer t.schema.definitionMu.RUnlock()
		}
		// Every scan, insert, and transaction that selected the old immutable
		// topology has now left it. No writer was stalled by that drain: old
		// mutation pipelines kept forwarding into the published generation.
		t.resolvePendingRepartitionSourceDeletes()
		t.repartitionPendingMu.Lock()
		unresolvedFinal := len(t.repartitionPendingSourceDels)
		t.repartitionPendingMu.Unlock()
		if unresolvedFinal != 0 {
			panic(fmt.Sprintf("repartition published %s with %d unresolved source deletes; old generation retained", t.Name, unresolvedFinal))
		}
		finalPending := applyPendingDeletes()
		if finalPending > 0 {
			fmt.Println("repartition: applied", finalPending, "final pending deletions after generation retirement")
		}

		total_count2 := uint64(0)
		for _, s := range newshards {
			total_count2 += uint64(s.Count())
		}
		if total_count2 < total_count {
			diff := total_count - total_count2
			if diff > total_count/10 {
				fmt.Println("warning: repartition count mismatch for", t.Name, ": before", total_count, "after", total_count2, "(", diff, "rows missing)")
			}
		}
		fmt.Println("activated new partitioning schema for", t.Name, "after", time.Since(start))

		t.mu.Lock()
		t.maintenanceKind = 0
		t.repartitionDualWriteActive.Store(false)
		t.repartitionSources.Store(nil)
		t.mu.Unlock()
		t.clearRepartitionTranslation()
		t.maintenanceMu.Unlock()

		for _, s := range oldshards {
			// Deliberately after successful schema publication and after the last
			// generation user. Persistent cleanup must never run on an active shard.
			GlobalCache.Remove(s)
			s.RemoveFromDisk()
		}

		if t.PersistencyMode == Cache && !t.isEphemeralQueryTable() {
			for _, s := range newshards {
				atomic.StoreUint64(&s.lastAccessed, uint64(time.Now().UnixNano()))
				GlobalCache.AddItem(s, int64(s.exclusiveSize()), TypeCacheEntry, cacheShardCleanup, shardLastUsed, nil)
			}
		} else if t.PersistencyMode != Memory && !t.isEphemeralQueryTable() {
			for _, s := range newshards {
				atomic.StoreUint64(&s.lastAccessed, uint64(time.Now().UnixNano()))
				GlobalCache.AddItem(s, int64(s.exclusiveSize()), TypeShard, shardCleanup, shardLastUsed, nil)
			}
		}
	}

	definitionHeld = false // retirement retains the definition through cleanup
	retired := make([]replacedShardGeneration, 0, len(oldshards))
	ready := true
	for _, shard := range oldshards {
		generation := replacedShardGeneration{shard, oldTopology.drained, oldTopology.retirementDependencies}
		retired = append(retired, generation)
		ready = ready && generation.ready()
	}
	finish := func() {
		for _, generation := range retired {
			generation.wait()
		}
		finishRetirement()
	}
	if ready {
		finish()
	} else {
		go finish()
	}
}

func (s *storageShard) partition(schema []shardDimension) (result map[int][]uint32) {
	// assigns each dataset into a target shard
	result = make(map[int][]uint32)

	/* this is already done from outside and all locks are kept until the rebuild is done
	s.mu.RLock() // TODO: somehow seal that shard such that future inserts/deletes are blocked or forwarded
	defer s.mu.RUnlock()
	*/
	values := make([]scm.Scmer, len(schema))

	/* collect main storage */
	maincols := make([]ColumnStorage, len(schema))
	for i, sd := range schema {
		maincols[i], _ = s.columns[sd.Column]
	}
	partitionMainRows(schema, s.main_count, &s.deletions, maincols, result)

	/* collect delta storage */
	deltacols := make([]int, len(schema))
	for i, sd := range schema {
		deltacols[i], _ = s.deltaColumns[sd.Column]
	}
	for idx, entry := range s.deltaRows() {
		if s.deletions.Get(uint(s.main_count + uint32(idx))) {
			continue
		}
		dataset := entry.Slice()
		for i, cs := range deltacols {
			values[i] = dataset[cs]
		}
		shardnum := computeShardIndex(schema, values)
		oldlist, _ := result[shardnum]
		result[shardnum] = append(oldlist, s.main_count+uint32(idx))
	}

	return
}
