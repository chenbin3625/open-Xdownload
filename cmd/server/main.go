package main

import (
	"context"
	"crypto/tls"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/httpapi"
	"github.com/chenbin3625/open-Xdownload/internal/jobs"
	"github.com/chenbin3625/open-Xdownload/internal/notify"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/proxy"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	if code := run(); code != 0 {
		os.Exit(code)
	}
}

func run() int {
	var addr string
	var dataDir string
	var webDir string
	var tlsCert string
	var tlsKey string
	var tlsAuto bool
	// Default to loopback so account setup can be completed before network exposure.
	// Docker sets 0.0.0.0 explicitly to support port mapping.
	flag.StringVar(&addr, "addr", envOrDefault("OPEN_XDOWNLOAD_ADDR", "127.0.0.1:8787"), "HTTP listen address")
	flag.StringVar(&dataDir, "data-dir", envOrDefault("OPEN_XDOWNLOAD_DATA_DIR", "data"), "application data directory")
	flag.StringVar(&webDir, "web-dir", envOrDefault("OPEN_XDOWNLOAD_WEB_DIR", "apps/web/dist"), "built web app directory")
	flag.StringVar(&tlsCert, "tls-cert", envOrDefault("OPEN_XDOWNLOAD_TLS_CERT", ""), "TLS certificate file; enables HTTPS, HTTP/2 and HTTP/3")
	flag.StringVar(&tlsKey, "tls-key", envOrDefault("OPEN_XDOWNLOAD_TLS_KEY", ""), "TLS private key file")
	flag.BoolVar(&tlsAuto, "tls-auto", envEnabled("OPEN_XDOWNLOAD_TLS_AUTO"), "issue a localhost self-signed cert (HTTPS + HTTP/2 + HTTP/3)")
	flag.Parse()
	listen := listenOptions{addr: addr, certFile: tlsCert, keyFile: tlsKey}
	if err := listen.validate(); err != nil {
		log.Print(err)
		return 1
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		log.Printf("create data dir: %v", err)
		return 1
	}
	// MkdirAll only sets the mode when creating the directory; tighten an
	// already-existing data dir so the secrets inside (DB with auth tokens and
	// storage passwords) are not traversable by other local users.
	if err := os.Chmod(dataDir, 0o700); err != nil {
		log.Printf("chmod data dir: %v", err)
	}

	dbPath := filepath.Join(dataDir, "open-xdownload.db")
	lock, err := acquireDataLock(dbPath + ".lock")
	if err != nil {
		log.Print(err)
		return 1
	}
	defer lock.Close()
	store, err := storage.Open(dbPath)
	if err != nil {
		log.Printf("open storage: %v", err)
		return 1
	}
	defer store.Close()
	// Restrict the SQLite file and its -wal/-shm sidecars to the owner; the DB
	// stores X auth_token/ct0 in cleartext, which modernc.org/sqlite otherwise
	// creates world-readable (0644).
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Chmod(dbPath+suffix, 0o600); err != nil && !os.IsNotExist(err) {
			log.Printf("chmod db%s: %v", suffix, err)
		}
	}

	if tlsAuto && !listen.tlsEnabled() {
		host, _, _ := net.SplitHostPort(addr)
		certFile, keyFile, err := ensureDevTLS(filepath.Join(dataDir, "tls"), host)
		if err != nil {
			log.Printf("tls-auto: %v", err)
			return 1
		}
		listen.certFile = certFile
		listen.keyFile = keyFile
		log.Printf("tls-auto: using %s", certFile)
	}
	var tlsCertPair *tls.Certificate
	if listen.tlsEnabled() {
		cert, err := tls.LoadX509KeyPair(listen.certFile, listen.keyFile)
		if err != nil {
			log.Printf("load TLS: %v", err)
			return 1
		}
		tlsCertPair = &cert
	}

	var bgWG sync.WaitGroup
	defer bgWG.Wait()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 环境变量里的 Cookie 同步成 env 账号；失败不阻断启动（账号池仍可用库里已有账号）。
	if err := syncEnvXAccounts(ctx, store); err != nil {
		log.Printf("sync env x accounts: %v", err)
	}
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		purgeExpiredXAccountLocks(ctx, store)
	}()
	// 媒体库快照（全表扫描 + 下载目录孤儿文件扫描）在后台预热，首次打开媒体库/统计页
	// 不必同步等待冷构建；构建不绑定本协程取消，停机时也不会中止已开始的扫描。
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		store.WarmLibrarySnapshot(ctx)
	}()

	// 代理池：加载代理列表、安装流量闸门并周期落库；任务与 HTTP 层共用同一个实例。
	proxyManager := proxy.NewManager(store)
	proxyManager.Start(ctx)
	var closeProxyOnce sync.Once
	closeProxy := func() {
		closeProxyOnce.Do(proxyManager.Close)
	}
	defer closeProxy()

	eventBus := jobs.NewEventBus()
	notifier := notify.NewDispatcher(store)
	var closeNotifierOnce sync.Once
	closeNotifier := func() {
		closeNotifierOnce.Do(notifier.Close)
	}
	defer closeNotifier()
	resolver := parser.NewService()
	manager := jobs.NewManager(store, resolver, eventBus)
	manager.SetNotifier(notifier)
	manager.SetProxyPool(proxyManager)
	// 账号检测始终用 xscrape 引擎的探测（独立的账号接口，不碰生产池）；数据源工厂
	// 默认就是 xscrape，只有显式 legacy 才保留 Manager 的 xclient 工厂。
	engine := newXScrapeEngine(store)
	engine.SetOnAccountDeactivated(func(accountID int64, screenName, reason string) {
		label := screenName
		if label == "" {
			label = "#" + strconv.FormatInt(accountID, 10)
		} else {
			label = "@" + label
		}
		notifier.Emit(notify.Event{
			Type:     "account.disabled",
			Title:    "X 账号已自动停用：" + label,
			Message:  reason,
			Severity: "error",
			Data:     map[string]any{"accountId": accountID, "screenName": screenName, "reason": reason},
		})
	})
	if jobs.ScraperMode() == jobs.ScraperLegacy {
		log.Printf("x: 数据源 legacy（xclient），已显式设置 %s=legacy", jobs.EnvScraper)
	} else {
		manager.SetXSourceFactory(engine.Source)
		log.Printf("x: 数据源 xscrape")
	}
	recoveredCount := 0
	if recovered, err := store.RequeueInterruptedJobs(ctx); err != nil {
		log.Printf("recover interrupted jobs: %v", err)
	} else if len(recovered) > 0 {
		recoveredCount = len(recovered)
		log.Printf("requeued %d interrupted jobs", len(recovered))
	}

	ln, err := listenTCP(addr)
	if err != nil {
		log.Printf("bind %s: %v", addr, err)
		return 1
	}
	defer ln.Close()
	boundAddr := ln.Addr().String()
	api := httpapi.NewServer(store, resolver, manager, eventBus)
	api.SetNotifier(notifier)
	api.SetProxyPool(proxyManager)
	if prober := homeProber(engine); prober != nil {
		api.SetHomeProber(prober)
	}
	handler := withWebApp(api.Routes(), webDir, api.InjectIndexHTML)
	h3Available := new(atomic.Bool)
	if listen.tlsEnabled() {
		handler = withHTTP3AltSvc(handler, listenPort(boundAddr), h3Available)
	}
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()
	server := newHTTPServer(boundAddr, handler)
	server.BaseContext = func(net.Listener) context.Context {
		return reqCtx
	}
	if tlsCertPair != nil {
		server.TLSConfig.Certificates = []tls.Certificate{*tlsCertPair}
	}
	// Shutdown 不会取消处理中请求的 ctx：关闭事件总线让 /api/events 长连接立即结束，
	// 否则只要浏览器开着页面，Shutdown 就要等满超时，manager.Stop() 来不及执行。
	server.RegisterOnShutdown(eventBus.CloseAll)
	var http3Server http3Closer
	var h3Conn net.PacketConn
	if listen.tlsEnabled() {
		pc, err := net.ListenPacket("udp", boundAddr)
		if err != nil {
			log.Printf("http3: bind udp %s: %v (TCP server continues)", boundAddr, err)
		} else {
			h3Conn = pc
			http3Server = newHTTP3Server(boundAddr, handler, server.TLSConfig)
			h3Available.Store(true)
		}
	}

	manager.Start(ctx)
	if recoveredCount > 0 {
		manager.Notify()
	}
	log.Printf("open-Xdownload version=%s commit=%s date=%s", version, commit, date)
	log.Printf("open-Xdownload API listening on %s://%s", listen.scheme(), ln.Addr().(*net.TCPAddr).String())
	if h3Available.Load() {
		log.Printf("HTTP/2 + HTTP/3 enabled (UDP %s)", boundAddr)
	}

	// errCh collects fatal errors from server goroutines; buffered so sends
	// never block even if main is not reading yet.
	errCh := make(chan error, 2)

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		if err := serveHTTP(server, ln, listen); err != nil && !isHTTPServerClosed(err) {
			log.Printf("serve: %v", err)
			errCh <- err
			stop()
		}
	}()
	if http3Server != nil && h3Conn != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if err := http3Server.Serve(h3Conn); err != nil && !isHTTPServerClosed(err) {
				h3Available.Store(false)
				// HTTP/3 is optional — log a warning but let TCP continue serving.
				log.Printf("http3: %v (TCP server continues)", err)
			}
		}()
	}

	<-ctx.Done()
	var shutdownWG sync.WaitGroup
	shutdownWG.Add(1)
	go func() {
		defer shutdownWG.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
			cancelReqs()
			_ = server.Close()
		}
	}()
	if http3Server != nil {
		shutdownWG.Add(1)
		go func() {
			defer shutdownWG.Done()
			h3ShutdownCtx, h3Cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer h3Cancel()
			if err := http3Server.Shutdown(h3ShutdownCtx); err != nil {
				log.Printf("http3 shutdown: %v", err)
				cancelReqs()
				_ = http3Server.Close()
			}
		}()
	}
	shutdownWG.Wait()
	cancelReqs()
	if h3Conn != nil {
		_ = h3Conn.Close()
	}
	bgWG.Wait()
	// 等待调度循环与活跃任务退出，再让 defer store.Close() 关闭数据库，
	// 避免 task goroutine 仍在写库时 DB 被关闭。
	drained := manager.Stop()
	// 服务端致命错误优先：即使排空也失败，仍然以非零退出，便于 docker/systemd 发现异常。
	exitCode := 0
	select {
	case err := <-errCh:
		if err != nil {
			exitCode = 1
		}
	default:
	}
	if !drained {
		// 主动停机（SIGTERM/SIGINT）时个别任务可能来不及收尾：只告警、以 0 退出，
		// 不能把"按了停止"编码成失败，否则 systemd Restart=on-failure /
		// docker --restart=on-failure 会把正常停机当成崩溃反复重启。
		// 致命错误仍以非零退出，但同样不能触发 defer store.Close() 与未退净的 worker 抢写。
		log.Printf("warning: 停机超时，仍有任务未退净；跳过数据库关闭直接退出（WAL 可在下次启动恢复）")
		closeProxy()
		closeNotifier()
		os.Exit(exitCode)
	}
	return exitCode
}

func envOrDefault(key string, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
