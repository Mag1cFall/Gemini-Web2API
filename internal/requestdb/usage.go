package requestdb

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
	"github.com/Mag1cFall/Gemini-Web2API/internal/pricing"
)

// stackLimit 是堆叠趋势单独显示的维度取值数，其余合并为其他
const stackLimit = 8

// recentWindow 是当前吞吐的统计窗口
const recentWindow = 5 * time.Minute

// entry 是参与汇总的一条原始记录或一组同键汇总
type entry struct {
	time            int64
	model           string
	account         string
	protocol        string
	apiKey          string
	state           string
	status          int
	requests        int64
	newRequests     int64
	deltaRequests   int64
	branchRequests  int64
	rebuildRequests int64
	inputTokens     int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	durationMS      int64
	firstEventMS    int64
	firstEvents     int64
	queueMS         int64
	duration        counts
	firstEvent      counts
	lastTime        int64
}

func setEntryContinuation(value *entry, mode string) {
	value.newRequests, value.deltaRequests, value.branchRequests, value.rebuildRequests = 0, 0, 0, 0
	switch mode {
	case "new":
		value.newRequests = 1
	case "delta":
		value.deltaRequests = 1
	case "branch":
		value.branchRequests = 1
	case "rebuild":
		value.rebuildRequests = 1
	}
}

// rowEntry 把一条已结束请求转换为汇总条目
func rowEntry(info *logging.RequestInfo) *entry {
	at, usage := finishedAt(info).UnixMilli(), usageOf(info)
	value := &entry{
		time: at, model: info.Model, account: info.Account, protocol: info.Protocol, apiKey: info.APIKey, state: info.State, status: info.Status,
		requests: 1, inputTokens: int64(usage.InputTokens), reasoningTokens: int64(usage.ReasoningTokens),
		replyTokens: int64(usage.ReplyTokens), totalTokens: int64(usage.TotalTokens), durationMS: info.DurationMS,
		queueMS: info.QueueMS, duration: single(info.DurationMS), lastTime: at,
	}
	setEntryContinuation(value, info.ContinuationMode)
	if first := info.FirstEventMS; first > 0 {
		value.firstEventMS, value.firstEvents, value.firstEvent = first, 1, single(first)
	}
	return value
}

// clone 返回不与扫描缓冲共享分布的副本
func (value *entry) clone() *entry {
	copied := *value
	copied.duration, copied.firstEvent = slices.Clone(value.duration), slices.Clone(value.firstEvent)
	return &copied
}

// combine 把同一汇总键的另一条目累加到当前条目
func (value *entry) combine(other *entry) {
	value.requests += other.requests
	value.newRequests += other.newRequests
	value.deltaRequests += other.deltaRequests
	value.branchRequests += other.branchRequests
	value.rebuildRequests += other.rebuildRequests
	value.inputTokens += other.inputTokens
	value.reasoningTokens += other.reasoningTokens
	value.replyTokens += other.replyTokens
	value.totalTokens += other.totalTokens
	value.durationMS += other.durationMS
	value.firstEventMS += other.firstEventMS
	value.firstEvents += other.firstEvents
	value.queueMS += other.queueMS
	value.duration = mergeCounts(value.duration, other.duration)
	value.firstEvent = mergeCounts(value.firstEvent, other.firstEvent)
	value.lastTime = max(value.lastTime, other.lastTime)
}

// dimension 返回条目在指定维度上的取值
func (value *entry) dimension(name string) string {
	switch name {
	case "model":
		return value.model
	case "account":
		return value.account
	case "api_key":
		return value.apiKey
	case "protocol":
		return value.protocol
	case "state":
		return value.state
	case "status":
		return strconv.Itoa(value.status)
	}
	return ""
}

// aggregate 累计一组条目；耗时与首个事件只统计成功请求，工具调用计为成功
type aggregate struct {
	requests        int64
	newRequests     int64
	deltaRequests   int64
	branchRequests  int64
	rebuildRequests int64
	succeeded       int64
	failed          int64
	canceled        int64
	rateLimited     int64
	inputTokens     int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	durationMS      int64
	firstEventMS    int64
	firstEvents     int64
	queueMS         int64
	duration        dense
	firstEvent      dense
	lastTime        int64
}

// add 累计一个条目
func (total *aggregate) add(value *entry) {
	total.requests += value.requests
	total.newRequests += value.newRequests
	total.deltaRequests += value.deltaRequests
	total.branchRequests += value.branchRequests
	total.rebuildRequests += value.rebuildRequests
	switch value.state {
	case logging.StateFailed:
		total.failed += value.requests
	case logging.StateCancelled:
		total.canceled += value.requests
	default:
		total.succeeded += value.requests
		total.durationMS += value.durationMS
		total.firstEventMS += value.firstEventMS
		total.firstEvents += value.firstEvents
		total.duration.add(value.duration)
		total.firstEvent.add(value.firstEvent)
	}
	if value.status == 429 {
		total.rateLimited += value.requests
	}
	total.inputTokens += value.inputTokens
	total.reasoningTokens += value.reasoningTokens
	total.replyTokens += value.replyTokens
	total.totalTokens += value.totalTokens
	total.queueMS += value.queueMS
	total.lastTime = max(total.lastTime, value.lastTime)
}

// stats 生成公开的汇总结构
func (total *aggregate) stats() UsageStats {
	stats := UsageStats{
		Requests: total.requests, Succeeded: total.succeeded, Failed: total.failed, Canceled: total.canceled,
		RateLimited: total.rateLimited, InputTokens: total.inputTokens, ReasoningTokens: total.reasoningTokens,
		ReplyTokens: total.replyTokens, TotalTokens: total.totalTokens,
		NewRequests: total.newRequests, DeltaRequests: total.deltaRequests,
		BranchRequests: total.branchRequests, RebuildRequests: total.rebuildRequests,
	}
	if total.succeeded > 0 {
		stats.Duration = latency(total.durationMS, total.succeeded, &total.duration)
	}
	if total.firstEvents > 0 {
		stats.FirstEvent = latency(total.firstEventMS, total.firstEvents, &total.firstEvent)
	}
	if total.requests > 0 {
		stats.QueueAvgMS = float64(total.queueMS) / float64(total.requests)
	}
	if total.lastTime > 0 {
		last := time.UnixMilli(total.lastTime).UTC()
		stats.LastAt = &last
	}
	return stats
}

// latency 由总和、数量与分布计算平均值与分位数
func latency(sum int64, count int64, distribution *dense) UsageLatency {
	values := distribution.quantiles(0.5, 0.95, 0.99)
	return UsageLatency{AvgMS: float64(sum) / float64(count), P50MS: values[0], P95MS: values[1], P99MS: values[2]}
}

// source 是统计段的读取来源
type source int

const (
	fromRequests source = iota
	fromHours
	fromDays
)

// table 返回来源的表名与时间列
func (from source) table() (string, string) {
	switch from {
	case fromHours:
		return "hours", "start"
	case fromDays:
		return "days", "start"
	}
	return "requests", "time"
}

// segment 是从同一来源读取的连续时间段
type segment struct {
	from   int64
	to     int64
	source source
}

// localDay 返回包含该时间的服务器本地日起止毫秒；夏令时跳过零点时以 time.Date 归一化后的时刻为界
func localDay(at int64) (int64, int64) {
	year, month, day := time.UnixMilli(at).In(time.Local).Date()
	midnight := func(offset int) int64 { return time.Date(year, month, day+offset, 0, 0, 0, 0, time.Local).UnixMilli() }
	if next := midnight(1); at >= next {
		return next, midnight(2)
	}
	return midnight(0), midnight(1)
}

// bucketStarts 返回覆盖 [from, to) 的对齐分桶起点；按天分桶按时区自然日对齐，其余按查询起点的时区偏移对齐
func bucketStarts(from, to time.Time, size time.Duration, location *time.Location) []int64 {
	var starts []int64
	if size >= 24*time.Hour {
		year, month, day := from.In(location).Date()
		for offset := 0; ; offset++ {
			start := time.Date(year, month, day+offset, 0, 0, 0, 0, location)
			if !start.Before(to) {
				return starts
			}
			starts = append(starts, start.UnixMilli())
		}
	}
	_, offset := from.In(location).Zone()
	step, shift := size.Milliseconds(), int64(offset)*1000
	for at := floorDiv(from.UnixMilli()+shift, step)*step - shift; at < to.UnixMilli(); at += step {
		starts = append(starts, at)
	}
	return starts
}

// bucketIndex 返回时间所在分桶的下标
func bucketIndex(starts []int64, at int64) int {
	return sort.Search(len(starts), func(index int) bool { return starts[index] > at }) - 1
}

// sameBucket 判断 [from, to) 是否落在单个分桶内，没有分桶时视为同一分桶
func sameBucket(starts []int64, from, to int64) bool {
	return starts == nil || bucketIndex(starts, from) == bucketIndex(starts, to-1)
}

// appendSegment 追加一段，与前一段同源且相接时合并
func appendSegment(segments []segment, part segment) []segment {
	if count := len(segments); count > 0 && segments[count-1].source == part.source && segments[count-1].to == part.from {
		segments[count-1].to = part.to
		return segments
	}
	return append(segments, part)
}

// plan 把 [from, to) 切成连续段：完整落在范围与单个分桶内的服务器本地日读取日汇总，其余部分按 planHours 切分
func plan(from, to int64, starts []int64) []segment {
	var segments []segment
	for start, end := localDay(from); start < to; start, end = localDay(end) {
		if start >= from && end <= to && sameBucket(starts, start, end) {
			segments = appendSegment(segments, segment{from: start, to: end, source: fromDays})
			continue
		}
		for _, part := range planHours(max(start, from), min(end, to), starts) {
			segments = appendSegment(segments, part)
		}
	}
	return segments
}

// planHours 把 [from, to) 切成连续段：完整落在范围与单个分桶内的整小时读取小时汇总，其余读取原始记录
func planHours(from, to int64, starts []int64) []segment {
	var segments []segment
	for hour := floorDiv(from, hourMS) * hourMS; hour < to; hour += hourMS {
		end, part := hour+hourMS, segment{from: max(hour, from), to: min(hour+hourMS, to)}
		if hour >= from && end <= to && sameBucket(starts, hour, end) {
			part.source = fromHours
		}
		segments = appendSegment(segments, part)
	}
	return segments
}

// filterSQL 返回维度筛选的 SQL 条件与参数，维度名同时是三张表的列名
func filterSQL(filters UsageFilters) (string, []any) {
	var clause strings.Builder
	var args []any
	for _, dimension := range UsageDimensions {
		values := filters[dimension]
		if len(values) == 0 {
			continue
		}
		clause.WriteString(" AND " + dimension + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")")
		for _, value := range values {
			args = append(args, value)
		}
	}
	return clause.String(), args
}

// scan 读取一个时间段内符合筛选的条目；visit 收到的条目在返回后会被复用
func (store *Store) scan(ctx context.Context, part segment, filters UsageFilters, visit func(*entry)) error {
	clause, filterArgs := filterSQL(filters)
	args := append([]any{part.from, part.to}, filterArgs...)
	table, column := part.source.table()
	value := &entry{}
	if part.source != fromRequests {
		rows, err := store.reads.QueryContext(ctx, `SELECT start, model, account, protocol, api_key, state, status, requests,
 new_requests, delta_requests, branch_requests, rebuild_requests,
 input_tokens, reasoning_tokens, reply_tokens, total_tokens, duration_ms, first_event_ms, first_events, queue_ms,
 duration_hist, first_event_hist, last_time FROM `+table+` WHERE `+column+` >= ? AND `+column+` < ?`+clause, args...)
		if err != nil {
			return err
		}
		var durations, firstEvents []byte
		for rows.Next() {
			if err := rows.Scan(&value.time, &value.model, &value.account, &value.protocol, &value.apiKey, &value.state,
				&value.status, &value.requests, &value.newRequests, &value.deltaRequests, &value.branchRequests, &value.rebuildRequests,
				&value.inputTokens, &value.reasoningTokens, &value.replyTokens, &value.totalTokens,
				&value.durationMS, &value.firstEventMS, &value.firstEvents, &value.queueMS, &durations, &firstEvents,
				&value.lastTime); err != nil {
				return errors.Join(err, rows.Close())
			}
			if value.duration, err = decodeCounts(durations); err != nil {
				return errors.Join(err, rows.Close())
			}
			if value.firstEvent, err = decodeCounts(firstEvents); err != nil {
				return errors.Join(err, rows.Close())
			}
			visit(value)
		}
		return errors.Join(rows.Err(), rows.Close())
	}
	rows, err := store.reads.QueryContext(ctx, `SELECT time, model, account, protocol, api_key, state, status,
 duration_ms, first_event_ms, queue_ms, input_tokens, reasoning_tokens, reply_tokens, total_tokens, continuation_mode
 FROM requests WHERE time >= ? AND time < ?`+clause, args...)
	if err != nil {
		return err
	}
	var duration, firstEvent [1]bucketCount
	var contMode string
	value.requests = 1
	for rows.Next() {
		if err := rows.Scan(&value.time, &value.model, &value.account, &value.protocol, &value.apiKey, &value.state, &value.status,
			&value.durationMS, &value.firstEventMS, &value.queueMS, &value.inputTokens, &value.reasoningTokens, &value.replyTokens,
			&value.totalTokens, &contMode); err != nil {
			return errors.Join(err, rows.Close())
		}
		setEntryContinuation(value, contMode)
		value.lastTime = value.time
		duration[0] = bucketCount{bucket: histogramBucket(value.durationMS), count: 1}
		value.duration, value.firstEvent, value.firstEvents = duration[:], nil, 0
		if value.firstEventMS > 0 {
			firstEvent[0] = bucketCount{bucket: histogramBucket(value.firstEventMS), count: 1}
			value.firstEvent, value.firstEvents = firstEvent[:], 1
		} else {
			value.firstEventMS = 0
		}
		visit(value)
	}
	return errors.Join(rows.Err(), rows.Close())
}

// spend 是按 Gemini API 单价估算的美元费用与有单价的请求数
type spend struct {
	cost   float64
	priced int64
}

// costs 是一段时间的总费用与各分桶费用
type costs struct {
	total   spend
	buckets []spend
}

// scanCost 从原始记录逐条按单价累加 [from, to) 内符合筛选的费用，starts 非空时同时累加到各分桶
func (store *Store) scanCost(ctx context.Context, from, to int64, starts []int64, filters UsageFilters) (costs, error) {
	clause, filterArgs := filterSQL(filters)
	rows, err := store.reads.QueryContext(ctx, `SELECT time, model, provider_model, input_tokens, reasoning_tokens, reply_tokens, status
 FROM requests WHERE time >= ? AND time < ?`+clause, append([]any{from, to}, filterArgs...)...)
	if err != nil {
		return costs{}, err
	}
	result := costs{buckets: make([]spend, len(starts))}
	var at, input, reasoning, reply int64
	var status int
	var model, provider string
	for rows.Next() {
		if err := rows.Scan(&at, &model, &provider, &input, &reasoning, &reply, &status); err != nil {
			return costs{}, errors.Join(err, rows.Close())
		}
		price, priced := pricing.Served(model, provider, time.UnixMilli(at))
		if !priced {
			continue
		}
		var succeeded int64
		if status < 400 {
			succeeded = 1
		}
		value := price.Cost(input > pricing.LongContext, input, reasoning, reply, succeeded)
		result.total.cost += value
		result.total.priced++
		if starts != nil {
			bucket := &result.buckets[bucketIndex(starts, at)]
			bucket.cost += value
			bucket.priced++
		}
	}
	return result, errors.Join(rows.Err(), rows.Close())
}

// usageDimensions 是报告分项包含的维度，比筛选维度多出 HTTP 状态码
var usageDimensions = append(slices.Clone(UsageDimensions), "status")

// Usage 返回时间范围内的汇总、上一周期、等价费用、逐桶趋势、堆叠序列、分项与筛选候选
func (store *Store) Usage(ctx context.Context, query UsageQuery) (UsageReport, error) {
	store.flush()
	location := query.Location
	now := time.Now()
	from, to := query.From.UnixMilli(), query.To.UnixMilli()
	starts := bucketStarts(query.From, query.To, query.Bucket, location)
	totals := &aggregate{}
	buckets := make([]*aggregate, len(starts))
	for index := range buckets {
		buckets[index] = &aggregate{}
	}
	groups := map[string]map[string]*aggregate{}
	for _, dimension := range usageDimensions {
		groups[dimension] = map[string]*aggregate{}
	}
	pairs := map[[2]string]*aggregate{}
	stack := map[string][][2]int64{}
	add := func(target map[string]*aggregate, key string, value *entry) {
		if target[key] == nil {
			target[key] = &aggregate{}
		}
		target[key].add(value)
	}
	visit := func(value *entry) {
		index := bucketIndex(starts, value.time)
		totals.add(value)
		buckets[index].add(value)
		for _, dimension := range usageDimensions {
			add(groups[dimension], value.dimension(dimension), value)
		}
		pair := [2]string{value.account, value.model}
		if pairs[pair] == nil {
			pairs[pair] = &aggregate{}
		}
		pairs[pair].add(value)
		key := value.dimension(query.Stack)
		if stack[key] == nil {
			stack[key] = make([][2]int64, len(starts))
		}
		stack[key][index][0] += value.requests
		stack[key][index][1] += value.totalTokens
	}
	segments := plan(from, to, starts)
	for _, part := range segments {
		if err := store.scan(ctx, part, query.Filters, visit); err != nil {
			return UsageReport{}, err
		}
	}
	previous := &aggregate{}
	for _, part := range plan(from-(to-from), from, nil) {
		if err := store.scan(ctx, part, query.Filters, previous.add); err != nil {
			return UsageReport{}, err
		}
	}
	recent := &aggregate{}
	if err := store.scan(ctx, segment{from: now.Add(-recentWindow).UnixMilli(), to: now.UnixMilli() + 1}, query.Filters, recent.add); err != nil {
		return UsageReport{}, err
	}
	current, err := store.scanCost(ctx, from, to, starts, query.Filters)
	if err != nil {
		return UsageReport{}, err
	}
	before, err := store.scanCost(ctx, from-(to-from), from, nil, query.Filters)
	if err != nil {
		return UsageReport{}, err
	}
	report := UsageReport{
		From: query.From.UTC(), To: query.To.UTC(), BucketSeconds: int64(query.Bucket / time.Second), GeneratedAt: now.UTC(),
		Totals: totals.stats(), Previous: previous.stats(), Cost: current.total.cost, PreviousCost: before.total.cost,
		PricedRequests: current.total.priced, PreviousPricedRequests: before.total.priced, StackBy: query.Stack,
		Recent:  UsageRecent{Minutes: int(recentWindow / time.Minute), Requests: recent.requests, Tokens: recent.totalTokens},
		Buckets: make([]UsageBucket, len(starts)), Groups: map[string][]UsageGroup{}, Pairs: []UsagePair{},
	}
	for index, start := range starts {
		report.Buckets[index] = UsageBucket{
			At: time.UnixMilli(start).UTC(), Cost: current.buckets[index].cost, PricedRequests: current.buckets[index].priced,
			UsageStats: buckets[index].stats(),
		}
	}
	for _, dimension := range usageDimensions {
		report.Groups[dimension] = rankGroups(groups[dimension])
	}
	for pair, total := range pairs {
		report.Pairs = append(report.Pairs, UsagePair{Account: pair[0], Model: pair[1], UsageStats: total.stats()})
	}
	slices.SortFunc(report.Pairs, func(a, b UsagePair) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Account, b.Account), strings.Compare(a.Model, b.Model))
	})
	report.Series = stackSeries(report.Groups[query.Stack], stack, len(starts))
	var latest sql.NullInt64
	if err := store.reads.QueryRowContext(ctx, `SELECT MAX(time) FROM requests`).Scan(&latest); err != nil {
		return UsageReport{}, err
	}
	if latest.Valid {
		at := time.UnixMilli(latest.Int64).UTC()
		report.LatestAt = &at
	}
	if labels, err := store.apiKeyLabels(ctx); err != nil {
		return UsageReport{}, err
	} else if len(labels) > 0 {
		report.APIKeyLabels = labels
	}
	if clause, _ := filterSQL(query.Filters); clause != "" {
		options, err := store.options(ctx, segments)
		if err != nil {
			return UsageReport{}, err
		}
		report.Options = options
		return report, nil
	}
	report.Options = map[string][]string{}
	for _, dimension := range UsageDimensions {
		report.Options[dimension] = optionValues(groups[dimension])
	}
	return report, nil
}

// apiKeyLabels 读取账本中已记录的 API key 不可逆标识到显示掩码的映射
func (store *Store) apiKeyLabels(ctx context.Context) (map[string]string, error) {
	rows, err := store.reads.QueryContext(ctx, `SELECT id, mask FROM api_keys`)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{}
	for rows.Next() {
		var id, mask string
		if err := rows.Scan(&id, &mask); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		labels[id] = mask
	}
	return labels, errors.Join(rows.Err(), rows.Close())
}

// rankGroups 按请求数降序、取值升序排列维度分项
func rankGroups(values map[string]*aggregate) []UsageGroup {
	groups := make([]UsageGroup, 0, len(values))
	for key, total := range values {
		groups = append(groups, UsageGroup{Key: key, UsageStats: total.stats()})
	}
	slices.SortFunc(groups, func(a, b UsageGroup) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Key, b.Key))
	})
	return groups
}

// stackSeries 取请求数最多的取值生成逐桶序列，其余取值合并为其他
func stackSeries(ranked []UsageGroup, values map[string][][2]int64, buckets int) []UsageSeries {
	series := []UsageSeries{}
	for index, group := range ranked {
		if index < stackLimit {
			series = append(series, UsageSeries{Key: group.Key, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		} else if index == stackLimit {
			series = append(series, UsageSeries{Other: true, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		}
		target := &series[len(series)-1]
		for bucket, value := range values[group.Key] {
			target.Requests[bucket] += value[0]
			target.Tokens[bucket] += value[1]
		}
	}
	return series
}

// options 返回各段内维度出现过的取值，带筛选的查询用它列出不受筛选影响的候选
func (store *Store) options(ctx context.Context, segments []segment) (map[string][]string, error) {
	seen := map[string]map[string]struct{}{}
	for _, dimension := range UsageDimensions {
		seen[dimension] = map[string]struct{}{}
	}
	values := make([]string, len(UsageDimensions))
	targets := make([]any, len(values))
	for index := range values {
		targets[index] = &values[index]
	}
	for _, part := range segments {
		table, column := part.source.table()
		rows, err := store.reads.QueryContext(ctx, `SELECT DISTINCT `+strings.Join(UsageDimensions, ", ")+` FROM `+table+
			` WHERE `+column+` >= ? AND `+column+` < ?`, part.from, part.to)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			if err := rows.Scan(targets...); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			for index, dimension := range UsageDimensions {
				seen[dimension][values[index]] = struct{}{}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	options := map[string][]string{}
	for dimension, values := range seen {
		options[dimension] = optionValues(values)
	}
	return options, nil
}

// optionValues 返回维度取值的升序列表，没有取值时为空列表
func optionValues[V any](values map[string]V) []string {
	return append([]string{}, slices.Sorted(maps.Keys(values))...)
}
