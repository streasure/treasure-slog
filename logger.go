// Package logger 提供高性能日志实现，基于 Go 原生 slog
package logger

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/streasure/treasure-slog/config"
	"github.com/streasure/treasure-slog/internal/writer"
)

// Hook 插件接口定义见 extensibility.go（BeforeWrite/AfterWrite + Event）

// Logger 接口定义日志方法
type Logger interface {
	Debug(ctx context.Context, format string, args ...any)
	Info(ctx context.Context, format string, args ...any)
	Warn(ctx context.Context, format string, args ...any)
	Error(ctx context.Context, format string, args ...any)
	With(args ...any) Logger
	WithContext(ctx context.Context) Logger
	AddHook(hook Hook) Logger
	Sync() error
	SetLevel(level string)
	GetLevel() string
}

// --- 对象池 ---

var logEntryPool = sync.Pool{
	New: func() any { return &logEntry{} },
}

// --- timingStats 核心路径耗时统计 ---

var timing = newTimingStats()

type timingStats struct {
	enabled atomic.Bool

	// 计数器
	logCalls       atomic.Int64 // log() 调用次数
	logFiltered    atomic.Int64 // 级别过滤丢弃次数
	logSyncPath    atomic.Int64 // 同步路径处理次数
	logAsyncPush   atomic.Int64 // 异步推入环形缓冲区次数
	logFallback    atomic.Int64 // 缓冲区满降级同步次数
	batchProcessed atomic.Int64 // 批量处理次数
	entriesHandled atomic.Int64 // 总处理日志条目数

	// 耗时累加（纳秒）
	logTotalNS      atomic.Int64 // log() 总耗时（含级别检查到推入/处理）
	levelCheckNS    atomic.Int64 // 级别检查耗时
	poolGetNS       atomic.Int64 // 对象池获取耗时
	ringBufPushNS   atomic.Int64 // 环形缓冲区 Push 耗时
	syncProcessNS   atomic.Int64 // 同步 processEntryDirect 耗时
	asyncProcessNS  atomic.Int64 // 异步 processEntry 耗时
	hookExecNS      atomic.Int64 // Hook 执行耗时
	slogCallNS      atomic.Int64 // slog.DebugContext/InfoContext 等调用耗时
	handlerHandleNS atomic.Int64 // FastHandler.Handle 序列化/写入耗时
	batchProcessNS  atomic.Int64 // worker.processBatch 总耗时
}

func newTimingStats() *timingStats {
	return &timingStats{}
}

// EnableTiming 开启或关闭耗时统计
func EnableTiming(enable bool) {
	timing.enabled.Store(enable)
}

// ResetTiming 重置所有统计计数器（不影响 enabled 状态）
func ResetTiming() {
	timing.logCalls.Store(0)
	timing.logFiltered.Store(0)
	timing.logSyncPath.Store(0)
	timing.logAsyncPush.Store(0)
	timing.logFallback.Store(0)
	timing.batchProcessed.Store(0)
	timing.entriesHandled.Store(0)
	timing.logTotalNS.Store(0)
	timing.levelCheckNS.Store(0)
	timing.poolGetNS.Store(0)
	timing.ringBufPushNS.Store(0)
	timing.syncProcessNS.Store(0)
	timing.asyncProcessNS.Store(0)
	timing.hookExecNS.Store(0)
	timing.slogCallNS.Store(0)
	timing.handlerHandleNS.Store(0)
	timing.batchProcessNS.Store(0)
}

// DumpTiming 输出耗时统计到 stderr
func DumpTiming() {
	if !timing.enabled.Load() {
		fmt.Fprintln(os.Stderr, "[treasure-slog] timing disabled, call EnableTiming(true) first")
		return
	}

	logCalls := timing.logCalls.Load()
	if logCalls == 0 {
		fmt.Fprintln(os.Stderr, "[treasure-slog] no log calls recorded")
		return
	}

	filtered := timing.logFiltered.Load()
	syncPath := timing.logSyncPath.Load()
	asyncPush := timing.logAsyncPush.Load()
	fallback := timing.logFallback.Load()
	batches := timing.batchProcessed.Load()
	handled := timing.entriesHandled.Load()

	fmt.Fprintf(os.Stderr, "\n=== treasure-slog 耗时统计 ===\n")
	fmt.Fprintf(os.Stderr, "总调用:           %d\n", logCalls)
	fmt.Fprintf(os.Stderr, "级别过滤丢弃:     %d (%.1f%%)\n", filtered, pct(filtered, logCalls))
	fmt.Fprintf(os.Stderr, "同步路径处理:     %d\n", syncPath)
	fmt.Fprintf(os.Stderr, "异步推入:         %d\n", asyncPush)
	fmt.Fprintf(os.Stderr, "降级同步(缓冲满): %d\n", fallback)
	fmt.Fprintf(os.Stderr, "批量处理次数:     %d\n", batches)
	fmt.Fprintf(os.Stderr, "处理条目总数:     %d\n", handled)

	printAvg("log() 总耗时", timing.logTotalNS.Load(), logCalls)
	printAvg("级别检查", timing.levelCheckNS.Load(), logCalls)
	printAvg("对象池获取", timing.poolGetNS.Load(), asyncPush)
	printAvg("环形缓冲区Push", timing.ringBufPushNS.Load(), asyncPush)
	printAvg("同步processEntry", timing.syncProcessNS.Load(), syncPath)
	printAvg("异步processEntry", timing.asyncProcessNS.Load(), handled)
	printAvg("Hook执行", timing.hookExecNS.Load(), handled)
	printAvg("slog调用", timing.slogCallNS.Load(), handled)
	printAvg("Handler.Handle", timing.handlerHandleNS.Load(), handled)
	printAvg("批量处理", timing.batchProcessNS.Load(), batches)
	fmt.Fprintln(os.Stderr, "=================================")
}

func printAvg(name string, totalNS int64, count int64) {
	if count == 0 {
		fmt.Fprintf(os.Stderr, "%-22s 0 (count=0)\n", name+":")
		return
	}
	avg := float64(totalNS) / float64(count)
	fmt.Fprintf(os.Stderr, "%-22s avg=%.0f ns  total=%d ns\n", name+":", avg, totalNS)
}

func pct(part, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total) * 100
}

// --- 辅助：带耗时的计时器 ---

// timingNoop 预分配的 no-op 函数，避免每次 startTimer 在禁用时分配闭包到堆
var timingNoop = func() {}

func (t *timingStats) startTimer(acc *atomic.Int64) (end func()) {
	if !t.enabled.Load() {
		return timingNoop
	}
	start := time.Now()
	return func() {
		acc.Add(int64(time.Since(start)))
	}
}

// --- logEntry ---

type logEntry struct {
	msg     string
	level   slog.Level
	ctx     context.Context
	args    []any
	handler slog.Handler // 捕获创建时的 handler，异步 worker 使用派生 handler 而非 base handler
	ts      time.Time    // 日志时间戳（避免 slog 内部再次调用 time.Now）
	preKeys []string     // 生产者捕获的预注入属性 key（异步 worker 构建 record 时去重）
}

func (e *logEntry) Reset() {
	e.ctx = nil
	e.level = 0
	e.msg = ""
	e.args = nil
	e.handler = nil
	e.ts = time.Time{}
	e.preKeys = nil
}

// --- ringBuffer 分片环形缓冲区 ---

// ringBuffer 分片设计：每个 worker 拥有一个独占 shard
// 生产者通过 round-robin 选择 shard，单 shard 仅多生产者单消费者（MPSC）
// MPSC 下 mutex 临界区最小化（仅 head/tail 推进），低竞争时性能优于无锁 CAS
type ringBuffer struct {
	shards []*rbShard
	next   atomic.Uint64 // round-robin 计数器
	ns     int           // shard 数量
}

type rbShard struct {
	buf  []*logEntry
	cap  uint64
	mask uint64
	head uint64
	tail uint64
	mu   sync.Mutex
	drop atomic.Int64
	// notify 是 cap=1 的唤醒邮箱：push 成功后非阻塞投递，消费者阻塞等待。
	// 取代 worker 侧 50µs~2ms 空转轮询（30 分钟压测中占 ~15% CPU）。
	notify chan struct{}
	_      [40]byte // cache line padding，防止 false sharing
}

func newRingBuffer(capacity int) *ringBuffer {
	return newShardedRingBuffer(capacity, 0)
}

func newShardedRingBuffer(capacity, shards int) *ringBuffer {
	c := max(uint64(capacity), 1024)
	if c&(c-1) != 0 { // 向上取整到 2 的幂
		c--
		c |= c >> 1
		c |= c >> 2
		c |= c >> 4
		c |= c >> 8
		c |= c >> 16
		c++
	}
	if shards <= 0 {
		shards = 1
	}
	perShard := max(c/uint64(shards), 256)
	if perShard&(perShard-1) != 0 {
		perShard--
		perShard |= perShard >> 1
		perShard |= perShard >> 2
		perShard |= perShard >> 4
		perShard |= perShard >> 8
		perShard |= perShard >> 16
		perShard++
	}
	rb := &ringBuffer{ns: shards}
	rb.shards = make([]*rbShard, shards)
	for i := 0; i < shards; i++ {
		rb.shards[i] = &rbShard{
			buf:    make([]*logEntry, perShard),
			cap:    perShard,
			mask:   perShard - 1,
			notify: make(chan struct{}, 1),
		}
	}
	return rb
}

func (rb *ringBuffer) Push(entry *logEntry) bool {
	if rb.ns <= 1 {
		return rb.shards[0].push(entry)
	}
	// round-robin 到 shard，减少单 shard 锁竞争
	idx := rb.next.Add(1) % uint64(rb.ns)
	return rb.shards[idx].push(entry)
}

func (s *rbShard) push(entry *logEntry) bool {
	s.mu.Lock()
	if s.tail-s.head >= s.cap {
		s.drop.Add(1)
		s.mu.Unlock()
		return false
	}
	s.buf[s.tail&s.mask] = entry
	s.tail++
	s.mu.Unlock()
	// 唤醒消费者：cap=1 邮箱合并唤醒（已有待处理信号则丢弃本次）
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return true
}

// ShardNotify 返回分片的通知通道（生产者 push 后非阻塞唤醒消费者）。
func (rb *ringBuffer) ShardNotify(shardIdx int) <-chan struct{} {
	if shardIdx < 0 || shardIdx >= rb.ns {
		return nil
	}
	return rb.shards[shardIdx].notify
}

// PopBatch 批量弹出（减少锁次数）：单消费者，连续推进 head
func (rb *ringBuffer) PopBatch(shardIdx int, batch []*logEntry) int {
	if shardIdx < 0 || shardIdx >= rb.ns {
		return 0
	}
	s := rb.shards[shardIdx]
	s.mu.Lock()
	n := 0
	for n < len(batch) && s.head < s.tail {
		batch[n] = s.buf[s.head&s.mask]
		s.buf[s.head&s.mask] = nil // 清空槽位，允许 GC 回收 logEntry 及其引用
		s.head++
		n++
	}
	s.mu.Unlock()
	return n
}

func (rb *ringBuffer) Dropped() int64 {
	var total int64
	for _, s := range rb.shards {
		total += s.drop.Load()
	}
	return total
}

// --- batchWriter 批量写入器 ---

type batchWriter struct {
	writer    io.Writer
	buffer    *bufio.Writer
	batchSize int
	interval  time.Duration
	timer     *time.Timer
	onError   func(error) // 定时 flush 等延迟写失败上报（nil 时静默丢弃）
	mu        sync.Mutex
	closed    bool
}

func newBatchWriter(writer io.Writer, batchSize int, interval time.Duration, onError func(error)) *batchWriter {
	if batchSize <= 0 {
		batchSize = 1024
	}
	if interval <= 0 {
		interval = time.Second
	}
	bufSize := max(batchSize*1024, 65536)
	bw := &batchWriter{
		writer:    writer,
		buffer:    bufio.NewWriterSize(writer, bufSize),
		batchSize: batchSize,
		interval:  interval,
		onError:   onError,
	}
	// 持锁启动定时器：flush/Close 都在锁内访问 bw.timer，
	// 构造侧的赋值也须在锁内，否则与首个 flush 回调构成数据竞争
	bw.mu.Lock()
	bw.timer = time.AfterFunc(interval, bw.flush)
	bw.mu.Unlock()
	return bw
}

func (bw *batchWriter) Write(p []byte) (n int, err error) {
	bw.mu.Lock()
	if bw.closed {
		bw.mu.Unlock()
		return 0, io.EOF
	}
	n, err = bw.buffer.Write(p)
	if err != nil {
		bw.mu.Unlock()
		return n, err
	}
	if bw.buffer.Buffered() >= bw.batchSize*1024 {
		err = bw.buffer.Flush()
	}
	bw.mu.Unlock()
	return n, err
}

func (bw *batchWriter) flush() {
	bw.mu.Lock()
	defer bw.mu.Unlock()
	if bw.closed {
		return
	}
	if bw.buffer.Buffered() > 0 {
		// 定时 flush 失败不中断主流程（下次 Write 会再试），但须上报给错误处理
		if err := bw.buffer.Flush(); err != nil && bw.onError != nil {
			bw.onError(err)
		}
	}
	if bw.timer != nil {
		bw.timer.Reset(bw.interval)
	}
}

func (bw *batchWriter) Close() error {
	bw.mu.Lock()
	defer bw.mu.Unlock()
	if bw.closed {
		return nil
	}
	var flushErr error
	if bw.buffer.Buffered() > 0 {
		flushErr = bw.buffer.Flush()
	}
	if bw.timer != nil {
		bw.timer.Stop()
	}
	// 不关闭底层 writer：其可能共享 os.Stdout 等全局资源，生命周期由拥有者管理
	bw.closed = true
	return flushErr
}

// --- networkWriter 网络写入器 ---

type networkWriter struct {
	connType string
	address  string
	timeout  time.Duration
	retry    int
	useTLS   bool
	conn     net.Conn
	mu       sync.RWMutex
}

func newNetworkWriter(cfg config.NetworkConfig) (*networkWriter, error) {
	nw := &networkWriter{
		connType: cfg.Type,
		address:  cfg.Address,
		timeout:  time.Duration(cfg.Timeout) * time.Second,
		retry:    cfg.Retry,
		useTLS:   cfg.TLS,
	}
	if err := nw.connect(); err != nil {
		return nil, err
	}
	return nw, nil
}

func (nw *networkWriter) connect() error {
	nw.mu.Lock()
	defer nw.mu.Unlock()
	if nw.conn != nil {
		nw.conn.Close()
		nw.conn = nil
	}
	var conn net.Conn
	var err error
	// 统一走 net.Dialer：超时由 dialer 控制（原 tls.Dial 没有超时，可能无限阻塞）
	d := &net.Dialer{Timeout: nw.timeout}
	switch nw.connType {
	case "tcp":
		if nw.useTLS {
			conn, err = tls.DialWithDialer(d, "tcp", nw.address, &tls.Config{})
		} else {
			conn, err = d.DialContext(context.Background(), "tcp", nw.address)
		}
	case "udp":
		conn, err = d.DialContext(context.Background(), "udp", nw.address)
	default:
		return fmt.Errorf("unsupported network type: %s", nw.connType)
	}
	if err != nil {
		return err
	}
	nw.conn = conn
	return nil
}

// splitLineFrames 按行拆分字节流（保留 '\n' 结尾）
// UDP 单个数据报上限 65507 字节，聚合缓冲可能远超该值，逐条发送才能保证可送达
func splitLineFrames(p []byte) [][]byte {
	var frames [][]byte
	start := 0
	for i := range p {
		if p[i] == '\n' {
			frames = append(frames, p[start:i+1])
			start = i + 1
		}
	}
	if start < len(p) {
		frames = append(frames, p[start:])
	}
	return frames
}

func (nw *networkWriter) Write(p []byte) (n int, err error) {
	frames := [][]byte{p}
	if nw.connType == "udp" {
		frames = splitLineFrames(p)
	}
	var lastErr error
	for i := 0; i <= nw.retry; i++ {
		nw.mu.RLock()
		conn := nw.conn
		nw.mu.RUnlock()
		if conn == nil {
			if err := nw.connect(); err != nil {
				lastErr = fmt.Errorf("network writer: reconnect failed: %w", err)
			} else {
				nw.mu.RLock()
				conn = nw.conn
				nw.mu.RUnlock()
			}
			if conn == nil {
				if i < nw.retry {
					time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
				}
				continue
			}
		}
		written := 0
		ok := true
		for _, frame := range frames {
			fn, werr := conn.Write(frame)
			written += fn
			if werr != nil {
				lastErr = werr
				ok = false
				break
			}
		}
		if ok {
			return written, nil
		}
		if i < nw.retry {
			time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
			nw.connect()
		}
	}
	if lastErr != nil {
		return 0, lastErr
	}
	return 0, fmt.Errorf("network writer: connection is nil")
}

func (nw *networkWriter) Close() error {
	nw.mu.Lock()
	defer nw.mu.Unlock()
	if nw.conn != nil {
		err := nw.conn.Close()
		nw.conn = nil
		return err
	}
	return nil
}

// --- httpWriter HTTP写入器 ---

type httpWriter struct {
	url    string
	client *http.Client
	retry  int
}

func newHTTPWriter(address string, timeout time.Duration, retry int) *httpWriter {
	return &httpWriter{
		url:   address,
		retry: retry,
		client: &http.Client{
			Timeout: timeout,
		},
	}
}

func (hw *httpWriter) Write(p []byte) (int, error) {
	var lastErr error
	for i := 0; i <= hw.retry; i++ {
		resp, err := hw.client.Post(hw.url, "application/json", bytes.NewReader(p))
		if err != nil {
			lastErr = err
			if i < hw.retry {
				time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
			}
			continue
		}
		// 读尽并关闭响应体：不 Drain 会让连接无法复用（keep-alive 失效）
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return len(p), nil
		}
		lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		if i < hw.retry {
			time.Sleep(time.Duration(i+1) * 100 * time.Millisecond)
		}
	}
	return 0, lastErr
}

func (hw *httpWriter) Close() error {
	hw.client.CloseIdleConnections()
	return nil
}

// --- SLogger ---

type SLogger struct {
	logger          *slog.Logger
	handler         slog.Handler                      // 缓存：避免每次 log 都调 l.logger.Handler()
	hooks           []Hook                            // Hook 插件（经 handler 链 hooksHandler 执行，非直接遍历）
	outputHandler   slog.Handler                      // 输出链（coreDecos + 扇出，未包 hooks/采样/错误处理），AddHook 重建用
	withArgs        []any                             // With/WithContext 注入的属性对，AddHook 重建时重放
	errHandler      func(error)                       // 写错误处理；nil = 默认打印 stderr
	pipelineDecos   []func(slog.Handler) slog.Handler // 管线级装饰器（采样之前），AddHook 重建用
	fileLogger      *writer.FileWriter
	level           *atomic.Int32  // 指针：With/WithContext 派生 logger 共享同一级别
	levelVar        *slog.LevelVar // 指针：TextHandler 动态级别共享
	ringBuf         *ringBuffer
	batchWriter     *batchWriter
	consoleWriter   *batchWriter // 控制台独立 batchWriter（当 console.format != log.format 时使用）
	networkWriter   io.WriteCloser
	cfg             *config.Config
	workers         []*worker
	wg              *sync.WaitGroup
	usePool         bool
	asyncEnabled    *atomic.Bool     // 是否启用异步模式；共享指针，Sync 后派生 logger 一并转同步
	lockFree        bool             // 是否启用无锁优化
	prealloc        bool             // 是否启用预分配
	syncOnce        *sync.Once       // 指针：With/WithContext/AddHook 派生 logger 共享同一个 Once，保证 Sync 不会双重关闭
	preAttrKeys     []string         // 派生 logger（With/WithContext）预注入的属性 key，用于 context 提取去重（派生后不可变，可安全共享）
	samplingHandler *SamplingHandler // 采样 handler（未启用时为 nil），用于 SamplingStats
}

// newAtomicBool 构造 *atomic.Bool
func newAtomicBool(v bool) *atomic.Bool {
	b := new(atomic.Bool)
	b.Store(v)
	return b
}

// --- worker ---

type worker struct {
	id       int
	logger   *SLogger
	stopCh   chan struct{}
	wg       *sync.WaitGroup
	stopOnce sync.Once // 保证 close(stopCh) 只执行一次，消除双关闭竞争
}

func (w *worker) start() {
	// Go 1.25+ 的 WaitGroup.Go：启动协程并在 run 返回时自动从 WaitGroup 移除
	w.wg.Go(w.run)
}

func (w *worker) run() {
	defer func() {
		// wg.Go 负责 Done，这里只需 recover 防止 worker 协程崩溃
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] worker %d panic recovered: %v\n", w.id, r)
		}
	}()

	batchSize := 1000
	flushMs := 10
	if w.logger != nil && w.logger.cfg != nil {
		if w.logger.cfg.Log.Async.BatchSize > 0 {
			batchSize = w.logger.cfg.Log.Async.BatchSize
		}
		if w.logger.cfg.Log.Async.FlushInterval > 0 {
			flushMs = w.logger.cfg.Log.Async.FlushInterval
		}
	}

	batch := make([]*logEntry, 0, batchSize)
	interval := time.Duration(flushMs) * time.Millisecond
	if interval <= 0 {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// 消费者阻塞等待生产者唤醒（cap=1 邮箱），彻底消除空转轮询：
	// 旧实现在空闲时 Gosched/50µs~2ms 短睡循环（压测中 ~15% CPU 空转）。
	var notify <-chan struct{}
	if w.logger != nil && w.logger.ringBuf != nil {
		notify = w.logger.ringBuf.ShardNotify(w.id)
	}

	drain := func() {
		for {
			n := w.logger.ringBuf.PopBatch(w.id, batch[:cap(batch)])
			if n == 0 {
				return
			}
			w.processBatch(batch[:n])
		}
	}

	for {
		// 安全检查（logger 热替换等罕见路径）：无 ring 时退化为仅靠 ticker/stop 驱动
		if w.logger == nil || w.logger.ringBuf == nil {
			select {
			case <-w.stopCh:
				return
			case <-ticker.C:
				continue
			}
		}

		drain()

		// 阻塞等待：生产者唤醒 / 兜底 flush tick（残批落盘）/ 停止
		select {
		case <-w.stopCh:
			drain()
			return
		case <-notify:
		case <-ticker.C:
		}
	}
}

func (w *worker) processBatch(batch []*logEntry) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] processBatch panic recovered: %v\n", r)
		}
	}()
	endBatch := timing.startTimer(&timing.batchProcessNS)
	defer endBatch()
	if timing.enabled.Load() {
		timing.batchProcessed.Add(1)
	}
	if w.logger == nil {
		return
	}
	for _, entry := range batch {
		if entry == nil {
			continue
		}
		w.logger.processEntry(entry)
		if w.logger.usePool {
			entry.Reset()
			logEntryPool.Put(entry)
		}
	}
}

func (w *worker) stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
}

// --- 全局实例 ---

var (
	globalLogger Logger
	once         sync.Once
)

// resolveLogPath 解析 log.file.path 为绝对路径
// 规则：
//
//  1. 绝对路径：filepath.Clean 规范化后使用
//  2. 相对路径：基于进程工作目录（即调用工程所在目录）解析
//  3. 以下情况直接报错，而不是把日志写进错误位置：
//     - 路径为空
//     - 工作目录获取失败（os.Getwd 出错）
//     - 工作目录位于系统临时目录（通常是编辑器以临时目录启动进程导致，
//     此时无法定位调用工程，日志会落到 tmp 下，属于运行环境配置错误）
func resolveLogPath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("log.file.path is empty")
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("cannot resolve relative log path %q (log.file.path): get working directory: %w", path, err)
	}
	if isTempDir(wd) {
		return "", fmt.Errorf("cannot resolve relative log path %q (log.file.path): working directory %q is inside the system temp dir; "+
			"run the program from the project directory or use an absolute path", path, wd)
	}
	return filepath.Join(wd, path), nil
}

// isTempDir 判断 dir 是否等于系统临时目录或位于其下
// Windows 路径大小写不敏感，统一按不敏感比较
func isTempDir(dir string) bool {
	tmp := os.TempDir()
	if tmp == "" {
		return false
	}
	if strings.EqualFold(dir, tmp) {
		return true
	}
	if len(dir) > len(tmp) && (dir[len(tmp)] == filepath.Separator || dir[len(tmp)] == '/') {
		return strings.EqualFold(dir[:len(tmp)], tmp)
	}
	return false
}

// New 创建日志记录器
// 返回具体类型 *SLogger（指针）：调用方持有具体类型可避免接口装箱，
// 便于编译器内联/去虚化；*SLogger 完整实现了 Logger 接口，需要接口处可直接隐式转换
// 路径约定：configPath 按调用方传入的原样使用；
// log.file.path 若为相对路径则基于进程工作目录（调用工程所在目录）解析。
// 工作目录缺失或位于系统临时目录时直接报错
// New 从配置文件路径构建 logger，可变参数 Option 提供代码级扩展（自定义输出/装饰器/Hook 等）
func New(configPath string, opts ...Option) (*SLogger, error) {
	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("load config error: %w", err)
	}
	return NewFromConfig(cfg, opts...)
}

// NewFromConfig 从内存 Config 构建 logger（程序化构造时先调用 cfg.ApplyDefaults()，
// 本方法会自动补调）；cfg 为 nil 时等价于全默认配置。扩展方式与 New 相同。
// 首个成功构建的实例成为包级全局 logger（与 New 一致）。
func NewFromConfig(cfg *config.Config, opts ...Option) (*SLogger, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	cfg.ApplyDefaults()

	var o sloggerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	// async.enabled 由 ApplyDefaults 处理默认值
	asyncEnabled := cfg.Log.Async.Enabled

	slogger := &SLogger{
		cfg:           cfg,
		hooks:         o.hooks,
		errHandler:    o.errHandler,
		pipelineDecos: o.pipelineDecos,
		wg:            &sync.WaitGroup{},
		usePool:       cfg.Log.Performance.UsePool,
		asyncEnabled:  newAtomicBool(asyncEnabled),
		lockFree:      cfg.Log.Performance.LockFree,
		prealloc:      cfg.Log.Performance.Prealloc,
		level:         &atomic.Int32{},
		levelVar:      &slog.LevelVar{},
		syncOnce:      &sync.Once{},
	}

	slogger.SetLevel(cfg.Log.Level)

	// 构建多输出 writer
	writers := []io.Writer{}

	// 控制台输出：支持独立 format
	// 当 console.format 与 log.format 不同时，控制台使用独立 handler
	consoleFormat := cfg.Log.Console.Format
	if consoleFormat == "" {
		consoleFormat = cfg.Log.Format // 默认与主格式一致
	}
	consoleIndependent := cfg.Log.Console.Enabled && consoleFormat != cfg.Log.Format

	if cfg.Log.Console.Enabled && !consoleIndependent {
		writers = append(writers, os.Stdout)
	}
	if cfg.Log.File.Enabled {
		// 相对路径基于调用工程所在目录解析；工作目录异常时直接报错
		logPath, err := resolveLogPath(cfg.Log.File.Path)
		if err != nil {
			return nil, err
		}
		fw, err := writer.NewFileWriter(writer.FileWriterConfig{
			Dir:        filepath.Dir(logPath),
			BaseName:   filepath.Base(logPath[:len(logPath)-len(filepath.Ext(logPath))]),
			Ext:        filepath.Ext(logPath),
			MaxSize:    int64(cfg.Log.File.Rotate.MaxSize) * 1024 * 1024, // MB -> bytes
			MaxBackups: cfg.Log.File.Rotate.MaxBackups,
			MaxAge:     time.Duration(cfg.Log.File.Rotate.MaxAge) * 24 * time.Hour, // 天-> duration
			Interval:   time.Duration(cfg.Log.File.Rotate.Interval) * time.Second,
		})
		if err != nil {
			return nil, fmt.Errorf("create file writer error: %w", err)
		}
		slogger.fileLogger = fw
		writers = append(writers, fw)
	}
	if cfg.Log.Network.Enabled {
		var nw io.WriteCloser
		if cfg.Log.Network.Type == "http" {
			nw = newHTTPWriter(cfg.Log.Network.Address,
				time.Duration(cfg.Log.Network.Timeout)*time.Second,
				cfg.Log.Network.Retry)
		} else {
			var err error
			nw, err = newNetworkWriter(cfg.Log.Network)
			if err != nil {
				return nil, fmt.Errorf("create network writer error: %w", err)
			}
		}
		slogger.networkWriter = nw
		writers = append(writers, nw)
	}
	// Option 注入的自定义输出：与配置输出并行写入
	writers = append(writers, o.writers...)

	var writer io.Writer
	if len(writers) == 1 {
		writer = writers[0]
	} else if len(writers) > 1 {
		writer = io.MultiWriter(writers...)
	} else {
		writer = io.Discard
	}

	// batchWriter 仅在异步模式下使用
	if asyncEnabled {
		slogger.batchWriter = newBatchWriter(writer, cfg.Log.Async.BatchSize,
			time.Duration(cfg.Log.Async.FlushInterval)*time.Millisecond,
			func(err error) { reportWriteError(err, o.errHandler) })
		writer = slogger.batchWriter
	}

	// 输出级装饰器：包在主输出 handler 外侧（扇出、采样、Hook 之前）
	outputHandler := slogger.createHandler(writer)
	for i := len(o.coreDecos) - 1; i >= 0; i-- {
		outputHandler = o.coreDecos[i](outputHandler)
	}

	// 控制台独立格式：当 console.format 与 log.format 不同时，创建独立控制台 handler
	if consoleIndependent {
		cw := newBatchWriter(os.Stdout, cfg.Log.Async.BatchSize,
			time.Duration(cfg.Log.Async.FlushInterval)*time.Millisecond,
			func(err error) { reportWriteError(err, o.errHandler) })
		consoleHandler := slogger.createConsoleHandler(cw, consoleFormat)
		outputHandler = slog.NewMultiHandler(outputHandler, consoleHandler)
		slogger.consoleWriter = cw
	}
	slogger.outputHandler = outputHandler

	// 采样在扇出之后统一包裹：文件与控制台共享同一采样计数，同一日志的去留决策一致
	if cfg.Log.Sampling.Enabled {
		slogger.samplingHandler = NewSamplingHandler(nil, SamplingOptions{
			Initial:    cfg.Log.Sampling.Initial,
			Thereafter: cfg.Log.Sampling.Thereafter,
			Tick:       time.Duration(cfg.Log.Sampling.Tick) * time.Second,
		})
	}

	// 组装完整处理链：输出 → Hook → 采样 → 写错误 → 管线级装饰
	handler := slogger.composeHandler()
	slogger.logger = slog.New(handler)
	slogger.handler = handler // 缓存 handler，processEntry 可直接调用

	// 异步模式：创建环形缓冲区和工作线程
	if asyncEnabled {
		bufSize := cfg.Log.Async.BufferSize
		if slogger.prealloc {
			bufSize = bufSize * 2
		}
		workerCount := cfg.Log.Async.Workers
		if slogger.lockFree && workerCount < 4 {
			workerCount = 4
		}
		// 分片环形缓冲区：shard 数 = worker 数，每个 worker 独占一个 shard
		slogger.ringBuf = newShardedRingBuffer(bufSize, workerCount)
		slogger.workers = make([]*worker, workerCount)
		for i := 0; i < workerCount; i++ {
			slogger.workers[i] = &worker{
				id:     i,
				logger: slogger,
				stopCh: make(chan struct{}),
				wg:     slogger.wg,
			}
			slogger.workers[i].start()
		}
	}

	// 不再挂 runtime.SetFinalizer 兜底：异步 worker 经 w.logger 强引用本对象，
	// worker 存活期间 SLogger 永远可达，finalizer 不会被触发（假安全网）。
	// 退出路径以 Sync() 为准（New 返回值持有者负责调用）。

	once.Do(func() { globalLogger = slogger })
	return slogger, nil
}

func (l *SLogger) createHandler(writer io.Writer) slog.Handler {
	var handler slog.Handler
	switch l.cfg.Log.Format {
	case "console", "text":
		l.levelVar.Set(slog.Level(l.level.Load()))
		handler = slog.NewTextHandler(writer, &slog.HandlerOptions{
			Level: l.levelVar,
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey {
					if t, ok := a.Value.Any().(time.Time); ok {
						a.Value = slog.StringValue(t.Format(time.RFC3339Nano))
					}
				}
				return a
			},
		})
	case "json", "":
		handler = NewFastHandler(writer, l.level)
	default:
		fmt.Fprintf(os.Stderr, "[treasure-slog] unknown format %q, falling back to json\n", l.cfg.Log.Format)
		handler = NewFastHandler(writer, l.level)
	}
	return handler
}

// createConsoleHandler 创建控制台专用 handler，支持独立格式
func (l *SLogger) createConsoleHandler(writer io.Writer, format string) slog.Handler {
	switch format {
	case "json":
		return NewFastHandler(writer, l.level)
	case "console", "text":
		l.levelVar.Set(slog.Level(l.level.Load()))
		return slog.NewTextHandler(writer, &slog.HandlerOptions{
			Level: l.levelVar,
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey {
					if t, ok := a.Value.Any().(time.Time); ok {
						a.Value = slog.StringValue(t.Format(time.RFC3339Nano))
					}
				}
				return a
			},
		})
	default:
		return NewFastHandler(writer, l.level)
	}
}

// --- 处理链组装 ---

// composeHandler 从输出链组装完整处理链：输出 → Hook → 采样 → 写错误 → 管线级装饰。
// New/NewFromConfig 与 AddHook 重建共用，保证链结构一致。
// 采样在 Hook 外侧：Hook 仅对通过采样的日志触发；写错误处理在采样外侧，覆盖全部写出路径。
func (l *SLogger) composeHandler() slog.Handler {
	h := l.outputHandler
	if h == nil {
		// 手动构造的 SLogger（测试/嵌入场景）：以当前 handler 为输出链
		h = l.handler
	}
	if h == nil {
		return nil
	}
	// Hook 先于 WithAttrs 包裹：hooksHandler.WithAttrs 会累积预注入属性供 Event 展示
	h = newHooksHandler(h, l.hooks)
	if len(l.withArgs) > 0 {
		h = h.WithAttrs(argsToAttrs(l.withArgs))
	}
	if l.samplingHandler != nil {
		h = l.samplingHandler.withNext(h)
	}
	// 写错误统一处理，避免静默丢弃（含 Sync 之后对已关闭 writer 的写入）
	h = newWriteErrorHandler(h, l.errHandler)
	for i := len(l.pipelineDecos) - 1; i >= 0; i-- {
		if l.pipelineDecos[i] != nil {
			h = l.pipelineDecos[i](h)
		}
	}
	return h
}

// cloneShared 复制派生 logger 所需的共享字段（handler/logger 供 rebuild 前回退/过渡使用，
// rebuild 成功后会被替换）
func (l *SLogger) cloneShared() *SLogger {
	return &SLogger{
		logger:          l.logger,
		handler:         l.handler,
		outputHandler:   l.outputHandler,
		errHandler:      l.errHandler,
		pipelineDecos:   l.pipelineDecos,
		fileLogger:      l.fileLogger,
		level:           l.level,
		levelVar:        l.levelVar,
		ringBuf:         l.ringBuf,
		batchWriter:     l.batchWriter,
		consoleWriter:   l.consoleWriter,
		networkWriter:   l.networkWriter,
		cfg:             l.cfg,
		workers:         l.workers,
		wg:              l.wg,
		usePool:         l.usePool,
		asyncEnabled:    l.asyncEnabled,
		lockFree:        l.lockFree,
		prealloc:        l.prealloc,
		syncOnce:        l.syncOnce, // 共享同一个 Once，保证 Sync 不会双重关闭
		preAttrKeys:     l.preAttrKeys,
		samplingHandler: l.samplingHandler,
	}
}

// rebuild 从 outputHandler + withArgs + hooks 重建完整处理链（AddHook 用）
func (l *SLogger) rebuild() {
	h := l.composeHandler()
	if h == nil {
		return
	}
	l.handler = h
	l.logger = slog.New(h)
}

// Handler 返回当前完整处理链（含装饰/Hook/采样/错误处理包装），供外部复用或测试
func (l *SLogger) Handler() slog.Handler {
	if l == nil {
		return nil
	}
	return l.handler
}

// --- 核心日志方法 ---

// safeArgs 确保args为偶数个（slog要求key-value成对），奇数时补齐
func safeArgs(args []any) []any {
	if len(args)%2 != 0 {
		newArgs := make([]any, len(args)+1)
		copy(newArgs, args)
		newArgs[len(args)] = "<missing-value>"
		return newArgs
	}
	return args
}

// argsToAttrs 将 key-value 对转换为 []slog.Attr（AddHook 重建链时重放 withArgs）
func argsToAttrs(args []any) []slog.Attr {
	args = safeArgs(args)
	attrs := make([]slog.Attr, 0, len(args)/2)
	for i := 0; i+1 < len(args); i += 2 {
		if k, ok := args[i].(string); ok {
			attrs = append(attrs, slog.Any(k, args[i+1]))
		} else {
			attrs = append(attrs, slog.Any(fmt.Sprint(args[i]), args[i+1]))
		}
	}
	return attrs
}

func (l *SLogger) log(ctx context.Context, level slog.Level, msg string, args ...any) {
	// 安全检查：防止nil SLogger
	if l == nil || l.logger == nil {
		return
	}

	// 级别过滤（热路径：先过滤再进 defer，避免无用 defer 开销）
	endLevel := timing.startTimer(&timing.levelCheckNS)
	var currentLevel slog.Level
	if l.level != nil {
		currentLevel = slog.Level(l.level.Load())
	}
	if currentLevel == 0 {
		currentLevel = slog.LevelInfo
	}
	if level < currentLevel {
		if timing.enabled.Load() {
			timing.logFiltered.Add(1)
			timing.logCalls.Add(1)
		}
		endLevel()
		return
	}
	endLevel()

	// 合并 defer：timing + recover，减少 defer 开销
	endTotal := timing.startTimer(&timing.logTotalNS)
	defer func() {
		endTotal()
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] log panic recovered: %v\n", r)
		}
	}()
	if timing.enabled.Load() {
		timing.logCalls.Add(1)
	}

	// 同步模式：直接处理，不走环形缓冲区
	if l.asyncEnabled == nil || !l.asyncEnabled.Load() || l.ringBuf == nil {
		if timing.enabled.Load() {
			timing.logSyncPath.Add(1)
		}
		l.processEntryDirect(ctx, level, msg, args)
		return
	}

	// 异步模式：获取日志条目，推入环形缓冲区
	var entry *logEntry
	endPool := timing.startTimer(&timing.poolGetNS)
	if l.usePool {
		if v := logEntryPool.Get(); v != nil {
			if e, ok := v.(*logEntry); ok {
				entry = e
			}
		}
	}
	if entry == nil {
		entry = &logEntry{}
	}
	endPool()

	entry.msg = msg
	entry.level = level
	entry.ctx = ctx
	entry.handler = l.handler     // 捕获派生 handler，异步 worker 使用
	entry.preKeys = l.preAttrKeys // 捕获预注入 key，worker 构建 record 时去重
	// 内联 safeArgs：偶数参数直接赋值（避免函数调用开销与堆分配）
	// 必须拷贝：异步模式下 worker 消费时调用方可能已复用底层数组
	if len(args)%2 == 0 {
		entry.args = append([]any(nil), args...)
	} else {
		entry.args = safeArgs(args)
	}
	entry.ts = time.Now() // 生产者设置时间戳，worker 直接使用避免重复调用

	endPush := timing.startTimer(&timing.ringBufPushNS)
	pushed := l.ringBuf.Push(entry)
	endPush()
	if timing.enabled.Load() {
		timing.logAsyncPush.Add(1)
	}

	if !pushed {
		// 缓冲区满：降级为同步处理
		if timing.enabled.Load() {
			timing.logFallback.Add(1)
		}
		l.processEntry(entry)
		entry.Reset()
		if l.usePool {
			logEntryPool.Put(entry)
		}
	}
}

// processEntryDirect 同步模式直接处理日志（绕过 slog.Logger，直接调用 handler.Handle）
func (l *SLogger) processEntryDirect(ctx context.Context, level slog.Level, msg string, args []any) {
	endSync := timing.startTimer(&timing.syncProcessNS)
	defer endSync()
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] processEntryDirect panic recovered: %v\n", r)
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}

	// 去重：已作为预存属性（With/WithContext）注入的 key 不再重复写入 record
	safeArgsVal := dropPreKeys(safeArgs(args), l.preAttrKeys)

	// 根据 stacktrace.level 配置追加堆栈
	if l.cfg != nil && l.cfg.Log.Stacktrace.Enabled && l.shouldAddStacktrace(level) {
		stackTrace := getStackTrace(l.cfg.Log.Stacktrace.Depth)
		safeArgsVal = append(safeArgsVal, "stacktrace", stackTrace)
	}

	endSlogCall := timing.startTimer(&timing.slogCallNS)
	if timing.enabled.Load() {
		timing.entriesHandled.Add(1)
	}

	// 直接调用 handler.Handle，绕过 slog.Logger 内部的 time.Now + Enabled 检查
	record := slog.NewRecord(time.Now(), level, msg, 0)
	record.Add(safeArgsVal...)
	if l.handler != nil {
		_ = l.handler.Handle(ctx, record)
	} else {
		_ = l.logger.Handler().Handle(ctx, record)
	}
	endSlogCall()
}

// shouldAddStacktrace 根据配置的 stacktrace.level 判断是否需要添加堆栈
func (l *SLogger) shouldAddStacktrace(level slog.Level) bool {
	if l.cfg == nil {
		return true // 默认：error 级别
	}
	cfgLevel := l.cfg.Log.Stacktrace.Level
	if cfgLevel == "" {
		return level >= slog.LevelError // 默认：error
	}
	switch cfgLevel {
	case "debug":
		return level >= slog.LevelDebug
	case "info":
		return level >= slog.LevelInfo
	case "warn":
		return level >= slog.LevelWarn
	case "error":
		return level >= slog.LevelError
	default:
		return level >= slog.LevelError
	}
}

func (l *SLogger) processEntry(entry *logEntry) {
	if l == nil || l.logger == nil {
		return
	}

	endProc := timing.startTimer(&timing.asyncProcessNS)
	defer endProc()
	if timing.enabled.Load() {
		timing.entriesHandled.Add(1)
	}

	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] processEntry panic recovered: %v\n", r)
		}
	}()

	ctx := entry.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	args := entry.args
	if len(args)%2 != 0 {
		args = safeArgs(args)
	}
	// 去重：已作为预存属性注入的 key 不再重复写入 record
	args = dropPreKeys(args, entry.preKeys)

	// 根据 stacktrace.level 配置追加堆栈
	if l.cfg != nil && l.cfg.Log.Stacktrace.Enabled && l.shouldAddStacktrace(entry.level) {
		stackTrace := getStackTrace(l.cfg.Log.Stacktrace.Depth)
		args = append(args, "stacktrace", stackTrace)
	}

	endSlogCall := timing.startTimer(&timing.slogCallNS)

	// 直接调用 handler.Handle，使用 entry.ts 避免重复 time.Now
	ts := entry.ts
	if ts.IsZero() {
		ts = time.Now()
	}
	// 优先使用 entry 中捕获的 handler（异步模式下为派生 handler），否则用 base handler
	h := entry.handler
	if h == nil {
		h = l.handler
	}
	record := slog.NewRecord(ts, entry.level, entry.msg, 0)
	record.Add(args...)
	if h != nil {
		_ = h.Handle(ctx, record)
	} else {
		_ = l.logger.Handler().Handle(ctx, record)
	}
	endSlogCall()
}

// --- 公开方法 ---

func (l *SLogger) Debug(ctx context.Context, format string, args ...any) {
	l.logf(ctx, slog.LevelDebug, format, args...)
}
func (l *SLogger) Info(ctx context.Context, format string, args ...any) {
	l.logf(ctx, slog.LevelInfo, format, args...)
}
func (l *SLogger) Warn(ctx context.Context, format string, args ...any) {
	l.logf(ctx, slog.LevelWarn, format, args...)
}
func (l *SLogger) Error(ctx context.Context, format string, args ...any) {
	l.logf(ctx, slog.LevelError, format, args...)
}

// logf Printf 风格日志：先检查级别，通过后才执行 fmt.Sprintf，避免无用格式化开销
func (l *SLogger) logf(ctx context.Context, level slog.Level, format string, args ...any) {
	if l == nil || l.logger == nil {
		return
	}
	var currentLevel slog.Level
	if l.level != nil {
		currentLevel = slog.Level(l.level.Load())
	}
	if currentLevel == 0 {
		currentLevel = slog.LevelInfo
	}
	if level < currentLevel {
		if timing.enabled.Load() {
			timing.logFiltered.Add(1)
			timing.logCalls.Add(1)
		}
		return
	}

	// 格式化消息：含 % 动词时 Sprintf；无 % 动词时直接复用 format
	//（跳过 fmt.Sprintf 避免整串拷贝分配），但 args 必须原样透传——
	// 否则调用方的附加字段被整批静默丢弃（共享日志出口的正确性陷阱）
	var msg string
	var extraArgs []any
	if strings.IndexByte(format, '%') >= 0 {
		msg = fmt.Sprintf(format, args...)
	} else {
		msg = format
		extraArgs = args
	}

	// 提取 context 中的 trace 信息，作为额外字段添加到日志
	contextArgs := extractContextInfo(ctx)
	if len(extraArgs) > 0 {
		contextArgs = append(contextArgs, extraArgs...)
	}
	l.log(ctx, level, msg, contextArgs...)
}

// withContext 内部方法：返回 *SLogger（避免接口装箱开销）
// 优化：只在 context 有值时才创建新实例
func (l *SLogger) withContext(ctx context.Context) *SLogger {
	if l == nil || l.logger == nil {
		return l
	}

	// 检查 context 是否有需要提取的值
	args := extractContextInfo(ctx)
	if len(args) == 0 {
		// context 没有 trace 信息，直接返回当前 logger，避免创建新实例
		return l
	}

	// 复用共享字段（不能用 sync.Pool：derived logger 生命周期由调用方管理，无法回收）
	newLogger := l.cloneShared()
	newLogger.hooks = l.hooks
	newLogger.withArgs = appendWithArgs(l.withArgs, args...)
	newLogger.preAttrKeys = mergePreKeys(l.preAttrKeys, args...)

	// 添加 context 字段
	slogLogger := l.logger.With(safeArgs(args)...)
	newLogger.logger = slogLogger
	newLogger.handler = slogLogger.Handler()

	return newLogger
}

// appendWithArgs 拷贝安全地追加属性对：共享底层数组时先复制，避免兄弟派生 logger 互相覆盖
func appendWithArgs(base []any, pairs ...any) []any {
	if len(pairs) == 0 {
		return base
	}
	out := make([]any, len(base), len(base)+len(pairs))
	copy(out, base)
	return append(out, pairs...)
}

func (l *SLogger) With(args ...any) Logger {
	if l == nil || l.logger == nil {
		return l
	}

	// 直接分配（不能用 sync.Pool：derived logger 生命周期由调用方管理，无法回收）
	newLogger := l.cloneShared()
	newLogger.hooks = l.hooks
	newLogger.withArgs = appendWithArgs(l.withArgs, args...)
	newLogger.preAttrKeys = mergePreKeys(l.preAttrKeys, args...)

	// 添加字段
	slogLogger := l.logger.With(safeArgs(args)...)
	newLogger.logger = slogLogger
	newLogger.handler = slogLogger.Handler()

	return newLogger
}

func (l *SLogger) WithContext(ctx context.Context) Logger {
	return l.withContext(ctx)
}

// SamplingStats 返回采样决策统计 (sampled, dropped)；未启用采样或 l 为 nil 时返回 0, 0
func (l *SLogger) SamplingStats() (sampled, dropped uint64) {
	if l == nil || l.samplingHandler == nil {
		return 0, 0
	}
	return l.samplingHandler.Sampled(), l.samplingHandler.Dropped()
}

func extractContextInfo(ctx context.Context) []any {
	if ctx == nil || ctx == context.Background() {
		return nil
	}
	// 懒分配：无匹配 key 时零分配（热路径 ctx 通常无追踪字段）
	var args []any
	for _, ck := range contextKeys {
		if v := ctx.Value(ck.key); v != nil {
			if args == nil {
				args = make([]any, 0, len(contextKeys)*2)
			}
			args = append(args, ck.name, v)
		}
	}
	return args
}

// contextKey 用于 context value 的类型安全 key，避免裸字符串碰撞
type contextKey struct{ name string }

// mergePreKeys 合并已预注入的属性 key（仅收集 string key）；无可收集 key 时直接返回 base（零分配）
func mergePreKeys(base []string, pairs ...any) []string {
	var keys []string
	for i := 0; i < len(pairs); i += 2 {
		if k, ok := pairs[i].(string); ok {
			if keys == nil {
				keys = make([]string, 0, len(base)+len(pairs)/2)
				keys = append(keys, base...)
			}
			keys = append(keys, k)
		}
	}
	if keys == nil {
		return base
	}
	return keys
}

// dropPreKeys 过滤掉已作为预存属性注入的 key（同一 key 至多输出一次），就地修改 args；
// 仅在派生 logger（pre 非空）上有开销，基础 logger 直接返回
func dropPreKeys(args []any, pre []string) []any {
	if len(pre) == 0 || len(args) < 2 {
		return args
	}
	w := 0
	for i := 0; i+1 < len(args); i += 2 {
		if k, ok := args[i].(string); ok {
			skip := false
			for _, pk := range pre {
				if pk == k {
					skip = true
					break
				}
			}
			if skip {
				continue
			}
		}
		if w != i {
			args[w] = args[i]
			args[w+1] = args[i+1]
		}
		w += 2
	}
	return args[:w]
}

// 内置 context key 常量
var (
	ContextKeyRequestID = &contextKey{"request_id"}
	ContextKeyUserID    = &contextKey{"user_id"}
	ContextKeySpanID    = &contextKey{"span_id"}
	ContextKeyTraceID   = &contextKey{"trace_id"}
)

// contextKeys 统一注册，extractContextInfo 遍历此列表
var contextKeys = []struct {
	key  *contextKey
	name string
}{
	{ContextKeyRequestID, "request_id"},
	{ContextKeyUserID, "user_id"},
	{ContextKeySpanID, "span_id"},
	{ContextKeyTraceID, "trace_id"},
}

// AddHook 追加 Hook 插件并重建处理链（Hook 插入采样内侧：仅通过采样的日志触发）。
// 返回新的派生 logger，共享异步缓冲/级别等资源；原 logger 不受影响。
func (l *SLogger) AddHook(hook Hook) Logger {
	if l == nil {
		return l
	}
	if hook == nil {
		return l // 忽略 nil hook，避免后续遍历无意义
	}
	newLogger := l.cloneShared()
	newLogger.hooks = make([]Hook, len(l.hooks)+1)
	copy(newLogger.hooks, l.hooks)
	newLogger.hooks[len(l.hooks)] = hook
	newLogger.withArgs = l.withArgs
	newLogger.rebuild()
	return newLogger
}

func (l *SLogger) SetLevel(level string) {
	if l == nil || l.level == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] SetLevel panic recovered: %v\n", r)
		}
	}()
	var slogLevel slog.Level
	switch level {
	case "debug":
		slogLevel = slog.LevelDebug
	case "info":
		slogLevel = slog.LevelInfo
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	case "":
		slogLevel = slog.LevelInfo // 空值等价于缺省级别，静默取默认
	default:
		fmt.Fprintf(os.Stderr, "[treasure-slog] unknown level %q, falling back to info\n", level)
		slogLevel = slog.LevelInfo
	}
	l.level.Store(int32(slogLevel))
	l.levelVar.Set(slogLevel)
	// FastHandler 通过 l.level 指针引用动态感知变化
	// TextHandler 通过 l.levelVar 指针引用动态感知变化
	// With/WithContext 派生的 logger 共享同一指针，级别变更全链路生效
}

func (l *SLogger) GetLevel() string {
	if l == nil || l.level == nil {
		return "info"
	}
	level := slog.Level(l.level.Load())
	switch level {
	case slog.LevelDebug:
		return "debug"
	case slog.LevelInfo:
		return "info"
	case slog.LevelWarn:
		return "warn"
	case slog.LevelError:
		return "error"
	default:
		return "info"
	}
}

func (l *SLogger) Sync() error {
	if l == nil {
		return nil
	}
	var errs []error
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] Sync panic recovered: %v\n", r)
		}
	}()
	l.syncOnce.Do(func() {
		// workers 字段只在 Sync 中置 nil，配合 sync.Once 保证并发 Sync 只执行一次
		for _, w := range l.workers {
			if w != nil {
				w.stop()
			}
		}
		if l.wg != nil {
			l.wg.Wait()
		}
		l.workers = nil
		if l.asyncEnabled != nil {
			l.asyncEnabled.Store(false) // 后续日志直接走同步路径，避免异步推入后降级的开销
		}
		if l.batchWriter != nil {
			if err := l.batchWriter.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if l.consoleWriter != nil {
			if err := l.consoleWriter.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if l.fileLogger != nil {
			if err := l.fileLogger.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if l.networkWriter != nil {
			if err := l.networkWriter.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	})
	return errors.Join(errs...)
}

// --- getStackTrace ---

func getStackTrace(depth int) string {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] getStackTrace panic recovered: %v\n", r)
		}
	}()
	if depth <= 0 {
		depth = 10
	}
	stack := make([]byte, 1024*depth)
	n := runtime.Stack(stack, false)
	return string(stack[:n])
}

// --- 全局函数 ---

func Debug(ctx context.Context, format string, args ...any) {
	if globalLogger != nil {
		globalLogger.Debug(ctx, format, args...)
	}
}
func Info(ctx context.Context, format string, args ...any) {
	if globalLogger != nil {
		globalLogger.Info(ctx, format, args...)
	}
}
func Warn(ctx context.Context, format string, args ...any) {
	if globalLogger != nil {
		globalLogger.Warn(ctx, format, args...)
	}
}
func Error(ctx context.Context, format string, args ...any) {
	if globalLogger != nil {
		globalLogger.Error(ctx, format, args...)
	}
}
func With(args ...any) Logger {
	if globalLogger != nil {
		return globalLogger.With(args...)
	}
	return nil
}
func WithContext(ctx context.Context) Logger {
	if globalLogger != nil {
		return globalLogger.WithContext(ctx)
	}
	return nil
}
func AddHook(hook Hook) Logger {
	if globalLogger != nil {
		return globalLogger.AddHook(hook)
	}
	return nil
}
func Sync() error {
	if globalLogger != nil {
		return globalLogger.Sync()
	}
	return nil
}
func SetLevel(level string) {
	if globalLogger != nil {
		globalLogger.SetLevel(level)
	}
}
func GetLevel() string {
	if globalLogger != nil {
		return globalLogger.GetLevel()
	}
	return ""
}

// SamplingStats 返回全局 logger 的采样决策统计 (sampled, dropped)；未启用采样时返回 0, 0
func SamplingStats() (sampled, dropped uint64) {
	if s, ok := globalLogger.(*SLogger); ok {
		return s.SamplingStats()
	}
	return 0, 0
}
func Recover() {
	if r := recover(); r != nil {
		stackTrace := getStackTrace(10)
		if globalLogger != nil {
			globalLogger.Error(context.Background(), "panic recovered: %v, stacktrace: %s", r, stackTrace)
		}
		panic(r) // 记录日志后重新抛出，避免静默吞掉 panic
	}
}

// --- SamplingHandler（对齐 zapcore.Sampler 语义：per-(level, message) + tick 窗口） ---

const (
	samplingLevels        = 4 // debug / info / warn / error 四个级别桶
	samplingBucketsPerLvl = 4096
)

type samplingCounter struct {
	resetAt atomic.Int64
	count   atomic.Uint64
}

type samplingCounters struct {
	counts [samplingLevels][samplingBucketsPerLvl]samplingCounter
}

// incCheckReset 计数并在窗口过期时重置（与 zapcore.counter.IncCheckReset 相同的 CAS 窗口推进逻辑）
func (c *samplingCounter) incCheckReset(now time.Time, tick time.Duration) uint64 {
	tn := now.UnixNano()
	resetAfter := c.resetAt.Load()
	if resetAfter > tn {
		return c.count.Add(1)
	}
	c.count.Store(1)
	newResetAfter := tn + tick.Nanoseconds()
	if !c.resetAt.CompareAndSwap(resetAfter, newResetAfter) {
		return c.count.Add(1)
	}
	return 1
}

// samplingLevelIndex 将 slog 级别映射到计数器组下标
func samplingLevelIndex(l slog.Level) int {
	switch {
	case l <= slog.LevelDebug:
		return 0
	case l < slog.LevelWarn:
		return 1
	case l < slog.LevelError:
		return 2
	default:
		return 3
	}
}

// samplingFnv32a 无分配字符串哈希，用于消息分桶（与 zap 相同：冲突合并计数，速度优先于绝对精确）
func samplingFnv32a(s string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	hash := uint32(offset32)
	for i := 0; i < len(s); i++ {
		hash ^= uint32(s[i])
		hash *= prime32
	}
	return hash
}

// samplingStats 采样决策计数，派生 handler 共享同一份（对应 zap SamplerHook 的可观测性）
type samplingStats struct {
	dropped atomic.Uint64
	sampled atomic.Uint64
}

type SamplingOptions struct {
	Initial    int           // 每窗口内每种 (级别, 消息) 前 N 条全量保留
	Thereafter int           // 窗口内超出 initial 后每 N 条保留 1 条；<=0 = 超出后全丢
	Tick       time.Duration // 采样窗口时长，<=0 时取 1s；窗口重置后重新放行 initial 条
}

// SamplingHandler 采样 handler：对同一窗口内重复出现的同级别同消息限速。
// 不同 (级别, 消息) 计数独立——info 洪水不影响 error 额度，每种错误消息都有自己的
// 保留额度；持续刷屏时每个 tick 仍保留 initial 条代表样本，证据限速而不消失。
type SamplingHandler struct {
	handler  slog.Handler
	options  SamplingOptions
	counters *samplingCounters
	stats    *samplingStats
}

func NewSamplingHandler(handler slog.Handler, options SamplingOptions) *SamplingHandler {
	return &SamplingHandler{
		handler:  handler,
		options:  options,
		counters: &samplingCounters{},
		stats:    &samplingStats{},
	}
}

// withNext 返回包装新内层 handler 的采样实例，共享计数器与统计（AddHook 重建链用）
func (h *SamplingHandler) withNext(next slog.Handler) *SamplingHandler {
	if h == nil {
		return nil
	}
	return &SamplingHandler{
		handler:  next,
		options:  h.options,
		counters: h.counters,
		stats:    h.stats,
	}
}

func (h *SamplingHandler) Handle(ctx context.Context, record slog.Record) error {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "[treasure-slog] SamplingHandler.Handle panic recovered: %v\n", r)
		}
	}()
	tick := h.options.Tick
	if tick <= 0 {
		tick = time.Second
	}
	ts := record.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	c := &h.counters.counts[samplingLevelIndex(record.Level)][samplingFnv32a(record.Message)%samplingBucketsPerLvl]
	count := c.incCheckReset(ts, tick)
	if count > uint64(h.options.Initial) {
		if h.options.Thereafter <= 0 || count%uint64(h.options.Thereafter) != 0 {
			h.stats.dropped.Add(1)
			return nil
		}
	}
	h.stats.sampled.Add(1)
	return h.handler.Handle(ctx, record)
}

// Dropped 返回因采样被丢弃的日志条数
func (h *SamplingHandler) Dropped() uint64 { return h.stats.dropped.Load() }

// Sampled 返回实际写出的日志条数
func (h *SamplingHandler) Sampled() uint64 { return h.stats.sampled.Load() }

func (h *SamplingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &SamplingHandler{
		handler:  h.handler.WithAttrs(attrs),
		options:  h.options,
		counters: h.counters,
		stats:    h.stats,
	}
}

func (h *SamplingHandler) WithGroup(name string) slog.Handler {
	return &SamplingHandler{
		handler:  h.handler.WithGroup(name),
		options:  h.options,
		counters: h.counters,
		stats:    h.stats,
	}
}

func (h *SamplingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.handler.Enabled(ctx, level)
}
