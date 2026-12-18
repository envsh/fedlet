
* fednet/p2put 在server端可能是集成的，也可能是独立进程
  server端有点重的，可能需要接入多种协议消息流，转换为fednet消息

* fednet/p2put 在client端可能是集成的，也可能是独立进程
  client端是最轻量的，只有一个与的fednet传输，fednet连接入p2p mesh
  client端的UI元素，可以简化到不分协议，也可以复杂到按照协议解析所有的消息

* fedbridge后端使用，接入多种协议，转换写入fednet。
  目前考虑使用http接口发送
  起到类似matterbridge的作用
  重量级包，应该很大

* fbprotocols 不同fed/nonfed协议后端消息源
    matrix/nostr/misskey/tox/tg/...
    irccloud无法连接非irc.irccloud.com的服务端！！！没法用
    免费帐号 add-server 受限(connecting_restricted)时代码回退 add-default-server
	github.com/microsoftgraph/msgraph-sdk-go/models 编译该包内存炸了，有问题
	不要引入该包。
	本协议组实现,注重拉取与透明转发消息,不做二次格式化.这样客户端只处理标准消息格式即可.
	发布统一为"条目原样转发":各协议把列表中的单条原始 JSON 条目逐条发布,
	并在每个条目顶级(0级)插入 proto_type(协议/来源类型)与 cycle_count(本轮条数),
	见 fbshared.InsertFlatFields(fbprotocols/fbshared/listmsg.go)。
	已生效协议:toutiao / zhihu / bilibili / xhs / weibo / bdtieba / sysinfo。
	sysinfo 是唯一的本机采集后端(fbprotocols/sysinfo/),不拉取任何外部数据:
	每 123s 采一次全机快照(host/cpu/mem/load/disk/io/net/temp/battery),整份
	序列化为**一条**发布(不是逐条转发列表),仍带顶级 proto_type=sysinfo /
	cycle_count=1(一轮一条)。无 build tag(始终编译),flag `-sysinfo-interval`,
	状态仅存 ~/.config/fedlet/sysinfo-state.json(只记 last_ok_at + 最近3条错误,
	不存指标)。数值取不到一律 -1(非 0)、bool 用 -1/0/1 三态、整类缺失(台式机
	无电池/VM 无温度)发空数组 + errors[] 说明原因,详见其 README.md。
	weibo 协议另有 Rust 版二次实现(fbprotocols/weibo/weibo_rs lib,
	Cargo.toml+weibo.rs+hotlist.rs 平铺、无 src/ 子目录),行为与 Go 版一致
	(条目原样转发 + 顶级 proto_type=weibo_hot/cycle_count),但 Go 与 Rust 两份
	实现共用 ~/.config/fedlet/weibo-state.json 去重状态,不可同时运行。

* fbtransports 不同fed协议传递层，libp2p/toxtcp/iroh-relay/freenet/hturnal
  客户端也要使用，必须轻量

* qlfed UI端
  qlfeditive

* web UI端

### 编程语言选择

* 客户端可以使用V
* 服务端不可使用V，编译部署复杂度问题

### 附后
* tls-client引入二进制大概涨了8M
