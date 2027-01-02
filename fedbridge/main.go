package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/envsh/toxera/fedkey"

	// "github.com/envsh/fedlet/fbvirtun"

	"github.com/envsh/libp2px/fbvirtun"

	"github.com/envsh/fedlet/fbprotocols/fbshared"
	"github.com/envsh/libp2px/dlog"
	"github.com/envsh/libp2px/p2put"
	"github.com/envsh/libp2px/pbecho"
	"github.com/envsh/libp2px/pbexec"
	"github.com/envsh/libp2px/pbtunnel"
)

var svccaps = serviceCapacities{}

type serviceCapacities struct {
	sendMessage    bool
	bookmark       bool
	clipboard      bool
	sqliteStore    bool
	joplinInstance bool
	filesyncPoint  bool
	forignProxy    bool
	hasDE          bool
	langServer     bool
	aiagentServer  bool
	ocrServer      bool
}

var syncDir string

// httpClient31s 推送/发布共用:强制 HTTP/1.1 且不复用连接(每次
// Connection: close),避免复用到对端已静默断开的陈旧连接导致
// Client.Timeout 在等响应头阶段超时。
var httpClient31s = &http.Client{
	Timeout: 31 * time.Second,
	Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
	},
}

var publishViaHTTP bool = true
var channel_name = "reddit"

func publish(protocol, channel string, v any) error {
	switch vv := v.(type) {
	case []byte:
		panic(fmt.Sprintf("publish: raw []byte not allowed (channel=%s, len=%d)", channel, len(vv)))

	// 是否要使用后端解析还是UI端解析呢,后端解析部署麻烦
	// 这个server层还是只做数据拉取,原样返回UI客户端,忽略统一化解析
	// mob上接收该类型事件,减小解析复杂度
	case fbshared.UnifiedMessage:
		data, err := json.Marshal(vv)
		if err != nil {
			return fmt.Errorf("publish: marshal UnifiedMessage: %w", err)
		}
		if len(data) == 0 {
			return fmt.Errorf("publish: empty UnifiedMessage")
		}
		btime := time.Now()
		if false {
			err = publishBytes(channel, data)
		}
		if err != nil {
			log.Println(channel, len(data), time.Since(btime), err)
		}
		log.Printf("publish: %s protocol=%s msgtype=%s msgid=%s format=%s chat=%s/%s user=%s/%s len(text)=%d attachments=%d",
			channel, vv.Protocol, vv.MsgType, vv.MsgID, vv.MsgFormat,
			vv.ChatID, vv.ChatName,
			vv.UserID, vv.Username,
			len(vv.Text), len(vv.Attachments))

		if matchPubMsg(data, "proto_type", "mobsub") {
			return nil
		}

		err = publishNtfy(protocol, channel, vv)
		if false {
			err = publishWebPush(protocol, channel, vv)
		} else {
			err = publishMozPush(protocol, channel, vv)
		}
		return err

	default:
		data, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("publish: marshal %T: %w", v, err)
		}
		os.WriteFile("/tmp/fedbrg_"+protocol+".json", data, 0644)
		if len(data) == 0 {
			return fmt.Errorf("publish: empty data")
		}
		btime := time.Now()
		err = publishBytes(channel, data)
		if err != nil {
			log.Println(channel, len(data), time.Since(btime), err)
		}

		return err
	}
}
func publishBytes(channel string, data []byte) error {
	if publishViaHTTP {
		url := fmt.Sprintf("http://127.0.0.1:4004/p2pin/send?topic=%s", channel)
		resp, err := httpClient31s.Post(url, "application/octet-stream", bytes.NewReader(data))
		if err != nil {
			return err
		}
		bcc, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		// log.Println(resp.StatusCode, url)
		if resp.StatusCode != 200 {
			return fmt.Errorf("%v %v", resp.StatusCode, string(bcc))
		}
		return nil
	}
	return p2put.PublishTopic(channel, data)
}

var DDLog = dlog.DDLog

func main() {
	checkMainStartup()
	cfg, p2putFs := p2put.ConfigFlags()
	cfg.Dht = false

	p2putFs.VisitAll(func(f *flag.Flag) {
		flag.Var(f.Value, f.Name, f.Usage)
	})
	flag.StringVar(&usepeer, "peerno", usepeer, "use which peer as tunnel dest, suffix 5 chars")
	flag.StringVar(&vlanpfx, "vlan", vlanpfx, "tun vlan ip prefix")
	flag.StringVar(&ntfyshTopic, "ntfysh-topic", "", "ntfy.sh topic for dual-publish (empty=disabled)")
	flag.StringVar(&ntfyshServer, "ntfysh-server", "https://ntfy.sh", "ntfy.sh server URL")
	mozpushUAID := flag.String("mozpush-uaid", "", "预注册的 Mozilla UAID(如 mozpush-reguaid.sh 输出);填了则启动 mobsub(订阅;自发送需 -mozpush-endpoint)")
	mozpushEndpoint := flag.String("mozpush-endpoint", "", "预注册的 Mozilla endpoint(如 mozpush-reguaid.sh 输出);自发送回环目标(空则不自发送)")
	flag.Parse()
	adbdStartupHook()
	loadMultiSourceConfig()
	seedFromFlags(flag.CommandLine)

	if *mozpushUAID != "" && !mobsubValidUAID(*mozpushUAID) {
		log.Fatalf("mozpush-uaid: 非法 UUID %q (需小写 dashed)", *mozpushUAID)
	}
	if *mozpushEndpoint != "" {
		if u, err := url.Parse(*mozpushEndpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			log.Fatalf("mozpush-endpoint: 无效的 URL %q (需要 http:// 或 https://)", *mozpushEndpoint)
		}
	}

	mypeerid := ""
	if true {
		// self read key file
		self, seed := localPeerIDFromKeyFile(cfg.KeyFile)
		mypeerid = self
		// self convert to ip
		var selfAddr string
		if mypeerid != "" {
			selfAddr = vlanpfx + strconv.Itoa(fbvirtun.StringToHostPart(mypeerid))
		}
		// 检测不满足则无效不改值
		if selfAddr != "" {
			simSelf.Name = fmt.Sprintf("fbip.%v", selfAddr)
			simSelf.Address = seed
			simSelf.PeerID = mypeerid
			currentPeerID = mypeerid
			simSelf.StatusMessage = peerID7()
			simSelf.StatusMessage = fmt.Sprintf("%v . . . %v", mypeerid[:7], peerID7())
		}
		log.Printf("self: keyfile=%s peerid7=%s virtip=%s", cfg.KeyFile, peerID7(), selfAddr)
		// log.Println(seed)
		// return
	}

	// ntfy.sh 参数校验
	if ntfyshTopic != "" {
		if len(ntfyshTopic) > 64 {
			log.Fatalf("ntfysh-topic: 长度超过 64 字符: %q", ntfyshTopic)
		}
		for _, c := range ntfyshTopic {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '-' || c == '_') {
				log.Fatalf("ntfysh-topic: 包含非法字符 %q (只允许字母数字和 - _)", ntfyshTopic)
			}
		}
	}
	if ntfyshServer != "" {
		u, err := url.Parse(ntfyshServer)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			log.Fatalf("ntfysh-server: 无效的 URL %q (需要 http:// 或 https://)", ntfyshServer)
		}
	}

	defer DDLog.ExitFlush()

	fbvirtun.VlanPfx = vlanpfx

	fbvirtun.InitVirTun(cfg.KeyFile)
	defer func() {
		checkMainNonRoot("cleanup.before")
		fbvirtun.CleanupDarwinRoutes()
		checkMainNonRoot("cleanup.after")
	}()
	checkMainNonRoot("main.after-init")
	if err := initWebpush(); err != nil {
		log.Println(err)
	}
	go runSoftunMain(mypeerid)
	go runSoftunPhyport(9559) // 9339+2

	// 注册节点初始化事件回调(检测循环启动前)
	nodeBus.On("bootready", onBootReady)
	nodeBus.On("target-peer", onTargetPeer)

	// 检测循环:host 未就绪 1s 重试,就绪后发射 bootready(成功即退出,天然单次)
	go func() {
		if fbvirtun.Tunov == nil {
			return
		}
		for {
			board, err := p2put.CollectBoard()
			if err == nil {
				nodeBus.Emit("bootready", board.PeerID)
				return
			}
			log.Printf("virtun: collect board: %v (retry in 1s)", err)
			time.Sleep(time.Second)
		}
	}()

	for _, info := range ProtocolStatuses() {
		if info.StartFn != nil {
			info.StartFn()
		}
	}

	p2put.InstallRestHandler("/p2pin", nil)
	p2put.OnEvent(onP2PTopicEvent)
	go p2put.MainLibp2p(*cfg)

	// go poll_toxrest()
	go poll_demopub()
	go poll_service_discovery()
	if *mozpushUAID != "" {
		go startMobSub(buildMobSubConfig(ntfyshServer, *mozpushUAID, *mozpushEndpoint))
	}
	// go poll_gomuks()
	// go echoLoop()
	go tunloop()

	proxy := pbtunnel.NewHTTPProxy()
	go func() {
		err := proxy.ListenAndServe(":9229")
		log.Println(err)
		// 	panic(err)
	}()
	defer proxy.Close()

	err := http.ListenAndServe(":4004", logUnknownRoute(http.DefaultServeMux))
	if err != nil {
		log.Println(err)
	}
}

const maxLogBody = 286

// statusRecorder 捕获响应状态码，用于判断是否为 404。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// logUnknownRoute 仅当请求未匹配任何路由(404)时记录方法、URL、参数和 body。
func logUnknownRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(io.LimitReader(r.Body, maxLogBody+1))
			// 保留未读部分，避免截断下游 handler 的 body
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		}
		next.ServeHTTP(rec, r)
		if rec.status == http.StatusNotFound {
			if len(body) > maxLogBody {
				body = body[:maxLogBody]
			}
			log.Printf("HTTP 404 %s %s query=%q body=%q remote=%s",
				r.Method, r.URL.Path, r.URL.RawQuery, body, r.RemoteAddr)
		}
	})
}

type emuKeyRing struct {
	seed [fedkey.SeedBytes]byte
}

func getKeyRingSeedHex(kr *fedkey.KeyRing) string {
	if kr == nil {
		return ""
	}
	enc := (*emuKeyRing)(unsafe.Pointer(kr))
	return strings.ToUpper(hex.EncodeToString(enc.seed[:]))
}

// localPeerIDFromKeyFile 从 fedkey keyfile(如 key.txt)提取本地 libp2p peer ID。
// 与 p2put 的 host ID(h.ID())同源:同一 ed25519 种子 → 相同 protobuf 编码 → 相同 base58。
func localPeerIDFromKeyFile(keyFile string) (string, string) {
	kr, err := fedkey.LoadKeyRing(keyFile, true)
	if err != nil {
		log.Printf("localpeerid: load keyring %s: %v", keyFile, err)
		return "", ""
	}
	pid := kr.Libp2pPeerID(fedkey.Libp2pEd25519)
	if pid == "" {
		log.Printf("localpeerid: empty peer id from %s", keyFile)
	}
	return pid, getKeyRingSeedHex(kr)
}

/*
结论: gzip 压缩和 HTTP Range 请求（Accept-Ranges, If-Range, Range 头等）是互斥的。
结论：net/http 标准库没有内建的自动 gzip 压缩中间件。
所以最终还是需要引入一个外部包或用标准库自己写一个 wrapper。之前讨论的几个选择依然成立：
1. github.com/NYTimes/gziphandler v1.1.1 — 最轻量，只依赖 stdlib，Go 1.11+ 兼容，一行代码集成
2. 自己写 ~30 行中间件 — 用 compress/gzip + sync.Pool，零外部依赖
3. github.com/klauspost/compress/gzhttp — 性能更好但依赖较重

err := http.ListenAndServe(":4004", gzip.GzipHandler(http.DefaultServeMux))
*/

func tunloop() {
	var peerid string

	srv := pbtunnel.NewDriftServer(peerid)
	driftsrv = srv
	go waitPeerCome(srv, peerid)
	log.Println("Listen on :9339 =>", peerid)
	err := srv.Listen(":9339")
	log.Println(err)
	if err == nil {
	}
	select {}
}

func waitPeerCome(srv *pbtunnel.DriftServer, peerid string) {
	btime := time.Now()
	for peerid == "" && usepeer != "" {
		time.Sleep(2 * time.Second)
		pl := getPeerList()
		for _, p := range pl {
			if strings.HasSuffix(p.ID, usepeer) {
				peerid = p.ID
				nodeBus.Emit("target-peer", peerid)
				log.Println("swito peered ", peerid, time.Since(btime))
				break
			}
		}
	}
}

var driftsrv *pbtunnel.DriftServer
var usepeer = "NtYLT" // default; index into dynamic PeerDB list
var vlanpfx = "10.0.0."

func echoLoop() {
	peerid := ""
	for i := 0; ; i++ {
		time.Sleep(8 * time.Second)
		msg := fmt.Sprintf("hello foo %v", i)

		btime1 := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ret, err := pbecho.Echo(peerid, msg, ctx)
		log.Println(ret, err, p2put.IsPeerConnected(peerid, true) || p2put.IsPeerConnected(peerid, false), time.Since(btime1))

		time.Sleep(2 * time.Second)
		btime2 := time.Now()
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		// res, err := pbexec.Exec(peerid, "uptime && uname -a", ctx2)
		res, err := pbexec.Exec(peerid, "uptime && uname -a && curl google.com", ctx2)
		log.Println(res, err, time.Since(btime2))

		cancel()
		cancel2()
	}
}
