# ADR-0029：控制面改为原生 API（Go + PostgreSQL）

- 状态：Proposed（以下文「验证：LB PoC」的结果定案）
- 日期：2026-12-02
- 依据：维护者讨论（"如果要做 iam，iam 要和几乎所有模块正交""开发 compute 确实让我们发现了 k8s api
  server 本身的限制""假如真的重构成 native api，这将会是最后的重构窗口""最重要的是他能真正收敛 AAA，目的是
  不再让 policy 分散在 infra repo 各处""跨对象事务可能会变得越来越重要"）。
- 定案后取代：[ADR-0001](0001-kubernetes-api-machinery.md)。部分取代：[ADR-0013](0013-api-only-control-plane-on-lxc.md)
  （k0s API-only 控制面、Flux 与 ESO）、[ADR-0016](0016-instance-node-services.md)（聚合子资源）、
  [ADR-0021](0021-client-certificates-via-csr.md)（CSR 客户端证书）、[ADR-0027](0027-ayatori-cli.md)
  中 kubeconfig 与 `kube-public/ayatori-login` 发现的部分。
- 需复审：[ADR-0011](0011-bucket-managed-by-ci-terraform.md)（其理由之一是授权需要单独建模，见「结果」）。
- 保持：[ADR-0006](0006-demand-driven-resource-scope.md) 的需求驱动原则。
- 部分修订于：[ADR-0030](0030-control-plane-modules-and-agent-protocol.md)（控制面的模块划分；节点 Agent 协议改用 gRPC）。

## 问题

### IAM 要收敛 AAA

homelab 的认证已经由 iam-login（OIDC）与 SPIFFE 收敛，授权与审计没有：策略散落在 homelab-infra 各处，
各自用后端的原生格式手写。以 zot 为例（`homelab-infra/apps/zot/values.yaml`，2026-12-02）：6 个仓库的授权以
JSON 字符串嵌在 Helm values 中，每个仓库都是同一个模板——CI 发布身份读写、维护者读写删、其余只读。这是
"角色绑定到资源"被逐仓库展开手抄。OpenBao policy、SeaweedFS IAM、各集群 RBAC 同理。

收敛后 Ayatori 成为策略的唯一来源：项目、主体、成员关系、角色绑定、资源归属都由它记录，再投射到各后端；
Ayatori 自己的 API 也按同一模型授权。授权因此与所有模块正交，Ayatori 成为带关系不变量的记录系统。

### kube-apiserver 的已验证限制

| 限制 | 出现位置 | 现状 |
|---|---|---|
| CRD 不支持自定义子资源 | 控制台、电源、换盘（ADR-0016） | 另写聚合 API server `ayatori-api`，APIService + 手写 EndpointSlice |
| 读权限无法按对象限制 | 计算 Agent 能读到所有实例配置（ADR-0015） | 配置中不得放密钥 |
| list/watch 不能按授权过滤结果 | 用户只应看到自己项目的对象 | 上游 KEP-4601（v1.34 GA）只能"不带 selector 就拒绝"；KEP-5681（v1.38 alpha）只覆盖写请求，把"列出我能看到的"留给未来的 KEP |
| 没有多对象事务与引用完整性 | VIP 分配、删除顺序（先删记录后释放地址）、项目删除、资源移交 | 以对象名唯一性当锁（IPAddress），finalizer 与 controller 最终一致地补齐 |
| 按身份限制写入需要准入策略 | LB/compute Agent 只写自己的对象 | 每个角色一份 ValidatingAdmissionPolicy |

IAM 落地后，后三项从边缘情况变成核心路径。

### 重构窗口

领域聚合与 adapter 不依赖 Kubernetes（Reconciler 即 Kubernetes adapter），controller 侧的迁移成本随时间
近似线性增长。随时间变硬的是线协议与它的客户端：LB/compute Agent 的 informer 与 server-side apply、
cloud-provider、CLI、homelab-infra 中的 Flux 清单。compute 尚未进入 Prod，是迁移成本最低的时刻。

## 备选

**A. 留在 kube-apiserver，扩展授权与选择性聚合。** 以 webhook authorizer 接入外部策略引擎，KEP-4601 的
selector 授权约束 Agent 只能 list/watch 自己的对象，需要时按资源写聚合 API server。能部分解决可见性：按名字
get 他人对象仍拦不住，list 结果仍不能过滤。不能解决事务与引用完整性。否决。

**B. kcp。** 2026-12-02 调研：CNCF Sandbox，API 全部 `v1alpha1`/`v1alpha2`，v0.34 仍有破坏性变更，依赖
kubernetes fork；存储只有 etcd，生产部署需要宿主 Kubernetes、etcd-druid、cert-manager、kcp-operator 与
front-proxy；没有多对象事务；list/watch 不按对象过滤，只能自写高权限 virtual workspace 按 label 注入
selector；子资源仍只有 status 与 scale；自带的 workspace/RBAC/MaximalPermissionPolicy 会与 Ayatori 的
项目模型形成两套授权模型。它解决的是大规模多租户共享 API，不是 Ayatori 的问题。否决。

**C. 上游 generic control plane（KEP-4080）。** KEP 仍为 provisional，没有独立 staging 库，样例只在
`k8s.io/kubernetes/pkg/controlplane/apiserver/samples`，使用需直接依赖 k/k。存储只有 etcd3（或经 kine
接 SQL，仍无事务语义）。否决。

**D. 原生 API，Java Spring Boot。** 动机是控制面看起来像典型的企业应用。逐项对照后 Spring 的红利很小：
授权引擎、watch、审计、收敛在两种语言中都要自己写；Go 多写的只是一层薄胶水（事务辅助函数、中间件链、
错误映射）。代价是领域聚合与 adapter 要用 Java 重写，Agent、CLI、cloud-provider、Terraform provider
仍是 Go，形成双语言。否决。

**E. 原生 API，Go + PostgreSQL。** 采纳，见下文。

## 决策

### 范围

- 需求驱动不变（ADR-0006）：只为真实、重复的管理缺口新增资源，不按云产品清单补齐。
- 镜像仓库（Repository）及其授权成为资源，起因是 zot 的策略。Ayatori 不运行 registry；zot 的部署、存储、
  扩展与 UI 仍归 homelab-infra。
- 投射式执行：OpenBao、PVE、SeaweedFS、其他集群不会在请求时回调 Ayatori，策略由 Ayatori 编译为后端原生
  格式并持续收敛。Ayatori 不可用时后端保留最后一次下发的策略。能在请求时委托判定的后端（如 registry 的
  token 协议）优先让 Ayatori 判定，待验证。

### 存储

- PostgreSQL，关系模型。不变量用约束、外键与事务表达：VIP 唯一是唯一约束，与 LoadBalancer 创建在同一事务；
  删除顺序是显式的删除状态机，不再拼 finalizer。
- spec/status 分离、generation/observedGeneration、乐观并发（版本列）沿用 Kubernetes 的约定，作为列实现。
- **控制面自己的 PostgreSQL 不由 Ayatori 管理**（Database 模块管理的实例不能承载控制面自身）。它的 HA、
  备份、恢复与 break-glass 访问在 Chef 层解决，取代 kubectl 作为 break-glass 路径。

### 进程模型

- **主进程**：API、认证、授权、审计、事务、领域聚合、workqueue、变更 broker。所有"下一步做什么、status 写
  什么"在主进程的事务中决定并提交。
- **reconciler 子进程**：按主进程直接连接的后端划分（powerdns、bao、zot……），不按资源划分；主机本地的
  后端仍由主机上的 Agent 收敛（如 LB 主机的 HAProxy，ADR-0022），不进主进程。只做 I/O：接收期望
  配置返回观察到的事实，接收动作返回结果；无状态，可随时重启。这是"adapter 返回事实、聚合决定下一步"的
  分层落成进程边界。
- 同一二进制以子命令区分角色，由主进程 spawn + exec（Go 运行时多线程，不做无 exec 的 fork）。通信复用
  hashicorp/go-plugin（Unix socket 上的 gRPC，自带握手、健康检查与协议版本协商），不自写协议。
- 子进程以 `PR_SET_PDEATHSIG` 随主进程退出；重启与退避由主进程监管，不交给 systemd 拆成独立服务。
- 主进程是 `ayatori-controlplane`，配置只来自启动参数（维护者选择，便于部署）：参数名与分组沿用 kube-apiserver
  （`--secure-port`、`--tls-cert-file`、`--oidc-issuer-url`……），每个参数也可由 `AYATORI_<参数名>` 环境变量给出，
  命令行优先。不用配置文件，也不用 viper：viper 的键不区分大小写、默认忽略未知键，多来源合并让生效值无处可查。
  未知的 `AYATORI_*` 变量与未知参数一样拒绝启动。key 经文件给出（`--*-file`），数据库密码经 libpq 的
  `PGPASSFILE` 或 `PGPASSWORD`，不写进 `--database-url`。证书文件变化后新连接即用新证书。
- 每个子进程只持有自己后端的凭据，由主进程经 socket 交付（privsep）。每次调用有超时；超时则杀掉重启，
  该次调用按"后端结果不确定"处理，由下一轮 observe 收敛。

### 收敛

- level-triggered，沿用 Kubernetes controller 的模式。workqueue 只在内存中，按 key 去重、限速、退避；
  复用 `k8s.io/client-go/util/workqueue`（不依赖 apiserver）。
- 启动时全量 list 入队，并周期性 resync。队列丢失不丢任何事实。
- 不使用 PostgreSQL 做任务队列，也没有任务表。长时间操作（迁移、导入、ManualTask）建模为 status 中的状态机。
- 如果将来需要消息系统，把真正的消息系统纳入设计，不在数据库上模拟。

### 变更 broker 与 watch

主进程内的 broker 是变更的唯一分发点，Agent 与客户端的 watch、主进程的 workqueue 都从它订阅：

```
Subscribe(kind, fromRevision) → 有序事件流 | ErrRevisionTooOld（客户端重新 list）
```

先例是 kube-apiserver 的 watch cache（每种资源一条存储 watch，内存环形缓冲，超出范围返回 410）。契约：

1. **revision 对客户端是不透明令牌**，只能原样回传，不能比较或运算。
2. **只承诺单对象有序，以及 list 与 watch 衔接不漏事件**，不承诺全局全序，为按 key 分区留余地。

事件来源 v1：单行计数器在写事务内自增分配 revision，写事务在提交前按该行串行化，分配顺序即提交顺序
（sequence 的分配顺序与提交顺序可能相反，会让 watcher 漏事件）。`LISTEN/NOTIFY` 只用来唤醒，正确性
不依赖它。写入量增长后的升级路径，只换来源、不改契约：

| 规模 | 来源 | 代价 |
|---|---|---|
| homelab | 单行计数器 | 写吞吐受限于该行 |
| 中等 | 可见性水位线：行记录 `xid8`，只投递低于 `pg_snapshot_xmin(pg_current_snapshot())` 的部分 | 长事务拖住水位线 |
| 较大 | 逻辑解码（pgoutput），revision 为提交 LSN | 复制槽 WAL 保留与主备切换 |
| 进程外消费方 | CDC 写入外部日志（NATS JetStream、Kafka），按 key 分区 | 多一套基础设施 |

### API 与客户端

- 契约先行（OpenAPI），服务端与 Go 客户端由生成器产出。CLI、Agent、cloud-provider、Terraform provider
  使用生成的客户端。生成器用 ogen：校验按契约生成代码；watch 用 SSE，事件 id 即 revision，生成的客户端
  断线后自带 Last-Event-ID 续传。oapi-codegen 的服务端校验依赖运行时解释契约的中间件，SSE 只给出原始
  字节流，两端都要自己补；它继续只用于第三方 Data Plane API 的客户端。
- 控制台、电源、换盘等运行时操作直接由主进程提供（含 Upgrade 流），取消聚合 API server。
- 资源路径没有 API group：集合直接位于项目（`/v1/projects/{p}/…`）或平台（`/v1/platform/…`）下，同一范围内
  的集合名对所有产品共用。属于某个产品的资源，kind 与集合名带产品前缀（`LoadBalancerHost` 与
  `loadbalancerhosts`、`LoadBalancerBackend` 与 `loadbalancerbackends`）；CRD 时代由 API group 限定的
  `Backend` 因此改名，Ayatori 中的“backend”另指南向实现。产品内部的字段不带前缀（端口的 `backendRef`）。
- GitOps 改走 Terraform provider（先例：terraform-provider-homelab、iam-login 的 provider）。期望状态仍在
  git 中声明，漂移在 plan 时可见；后端到 Ayatori 状态的持续收敛仍由 reconciler 负责。Flux 与 ESO 随
  kube-apiserver 退役。

### 认证、授权与审计

- 认证：人经 iam-login OIDC；workload、Agent、节点与自动化经 SPIFFE。Agent 身份由 SPIFFE 取代 CSR 客户端
  证书，用 JWT-SVID（维护者选择）：与 workload 同一条 bearer 路径，能穿过终止 TLS 的网关；否决 X.509-SVID
  mTLS：TLS 必须由控制面自己终止，服务端要维护 bearer 与 mTLS 两条认证路径。代价是 token 在有效期内可被重放
  （限定了 audience）。
  - API 只接受 bearer token（`internal/controlplane/authn`）：人用 iam-login 签发的 ID token（主体是 `sub`，组来自
    `groups` claim），workload 与 Agent 用 SPIRE 签发的 JWT-SVID（主体是 SPIFFE ID），audience 都是环境的
    clientID，与 ADR-0027 的 CLI 凭据相同。`iss` 是 iam-login 的按 ID token 用 go-oidc 验证，discovery 在第一次
    遇到它的 token 时进行；`sub` 是 SPIFFE ID 的按 JWT-SVID 验证，密钥是本机 SPIRE agent 经 Workload API 公布的
    JWT bundle（持续 watch，agent 断开时沿用最后的 bundle），只接受配置的信任域。控制面因此不经网络访问 SPIRE
    的 OIDC discovery：ADR-0021 否决 JWT-SVID 的理由（SPIRE 在 Kubernetes 中，控制面将来可能运行在计算后端管理
    的机器上，形成循环依赖）由此消除，剩下的依赖是本机的 SPIRE agent。签发方或 agent 不可达都不阻塞启动
    （与 kube-apiserver 的结构化认证配置相同），此时请求得到 503 而不是 401：token 无法验证不是调用方的错。
  - 发现（取代 `kube-public/ayatori-login`，维护者选择）：`GET /v1/discovery` 是唯一不认证的操作，公布 issuer、
    clientID 与服务端证书的 CA；客户端的流程同 ADR-0027（先不校验证书读取 CA，比对指纹或部署方给出的 CA，再以它
    校验证书读取），见 `sdk.Discover`。CA 由部署方以 `--discovery-ca-file` 给出：服务端证书链通常不含根，取链中
    最后一张可能公布的是中间证书。放在版本化的 API 中而不是 `/.well-known/`，契约中的 `security: []` 即是匿名
    操作的唯一来源，授权规则与之核对。
- 授权：嵌入 OpenFGA 作为求值引擎（`internal/controlplane/authz`，模型 `model.fga`）。依据：维护者讨论
  （"openfga 的模型可能是对的""与其搞 k8s 的 rbac model 不如同时也研究一下主流 cloud 的 model""如果我们接受
  最终一致性呢？"），以及对 AWS、GCP、Azure、OpenStack、Proxmox VE 授权模型的调研。
  - 形态参照 k8s RoleBinding 与 Azure role assignment：每条授权是一个独立资源 `{role, subject, target}`，
    不可修改，同一范围内相同的角色与主体只能绑定一次。一条绑定对应 Terraform 的一个资源与 OpenFGA 的一条
    tuple，并发修改互不冲突，生效状态落在单条绑定上。
  - 绑定只放在两处：`/v1/platform/rolebindings` 与 `/v1/projects/{p}/rolebindings`（同 k8s 只在 namespace 中
    放 RoleBinding）。授予项目中的单个对象用 `target`（`<collection>/<name>`，与对象在项目下的路径相同）表达，
    项目的列表包括这些绑定，可按 target 过滤。否决在每个对象下挂子集合（Azure 式扩展资源）：每新增一种资源
    多 4 个端点，"谁能访问这个项目"要逐个对象查询。
  - 角色是预定义的：view ⊂ edit ⊂ admin（与 k8s 默认角色同名；维护者确认"只读，edit 和 admin 三层基本就
    够用了"），项目上的角色作用于其中的对象；另有独立的 `service`（只能授予 workload，读取项目中的对象并写
    status）与平台级 admin，不由"某个项目的 admin"推导全局权限（OpenStack 为此花了约 14 年）。不提供自定义
    角色：homelab 没有需要自定义权限集合的场景，而 OpenFGA 中的自定义角色要把每条绑定展开为"权限 × 范围"条
    tuple，改角色定义还要重投射全部引用它的绑定；需要时另加 Role 资源，绑定的形态不变。不做 deny、边界策略与
    条件，需要时作为独立一层再评估。
  - 主体：API 上写作 `user:<OIDC sub>`、`group:<组名>` 或 SPIFFE ID；投射为 `user:<sub>`、`group:<名字>#member`、
    `workload:<trust domain><path>`（SPIFFE ID 去掉 scheme，OpenFGA 的 id 不允许 `:`）。用户以 sub 标识：
    用户名在删除后可能被重用，同名新用户会继承旧授权；把用户名解析为 sub 由 CLI 与 Terraform provider（data
    source）负责。组成员关系来自 token，检查时作为 contextual tuples 传入，不存储。
  - 数据源：绑定由 Ayatori 记录，与其他资源同一事务、带审计；投射（`internal/controlplane/projection`）把绑定
    与对象的结构关系（属于哪个项目）写成 tuples。结构关系在检查时也作为 contextual tuples 传入，刚创建的对象
    不必等投射。
  - 投射机制：单个消费者直接读变更日志，按 revision 顺序应用（OpenFGA 写入忽略重复与缺失，重放幂等），
    维护水位——水位为 R 表示 R 及之前的变更（包括撤销）都已生效。启动时、变更日志已压缩过水位时与定期（默认
    10 分钟）用全量比对（一致快照中的事实对比引擎中的全部 tuples）修复漂移，修复后从快照的 revision 继续。
    修复与应用在同一循环中串行，而不是另起一个按对象的 level-triggered 循环：修复读取快照后、写入前若有撤销
    被应用，并发的修复会把 tuple 写回，水位却已表示撤销生效。写入失败时水位停住、滞后上涨，不跳过任何变更。
    这依赖控制面只有一个主进程（见「进程模型」）；水位只在内存中，重启时先全量修复。
  - 一致性：最终一致。撤销在投射完成后生效；投射滞后（当前 revision 与水位之差，指标
    `ayatori_authz_projection_lag_revisions`）告警。绑定带 `state`（`Pending` 或 `Active`），读取时按水位计算
    （绑定不可修改，revision 不超过水位即 `Active`），Terraform 创建后等到 `Active`。水位只在内存中，主进程重启后
    全量修复完成前已生效的绑定也报告 `Pending`：宁可让调用方多等，不报告未经确认的生效；删除立即生效于记录，撤销的进度只由滞后指标反映（维护者选择，否决删除时
    先进入 `Revoking`、投射后由投射回写删除：投射要写回数据库，对象移除时的绑定也要两阶段删除）。token 中的
    组在 token 过期前不随 IdP 变化。先例：AWS 不承诺上限，GCP
    通常 2–7 分钟，Azure 最多 10 分钟，OpenStack 各服务缓存 token 验证结果 300s。
  - list：API 只在项目内列出对象并分页，不提供跨项目列出全部资源的接口（管理员同样如此）。先在项目上检查
    list 权限，通过则从控制面数据库分页返回；否则用 ListObjects 取主体凭对象级绑定（模型中的 `granted`，不含
    项目级继承）可见的对象，再与项目求交，结果规模等于该主体的对象级绑定数。因此保留 OpenFGA 的默认上限
    （1000 条、3s）。OpenFGA 达到上限或截止时间时静默返回截断结果，`authz.Engine` 把它报告为错误（fail
    closed）。BatchCheck 只用于少量对象：每次检查沿角色阶梯与继承链扇出多次元组查询。watch 对每个事件单独
    检查。
  - OpenFGA 的表与它的 goose 版本表放在独立的 `openfga` schema，否则与控制面共用 `goose_db_version`；迁移由
    我们的 goose provider 执行 OpenFGA 随版本发布的 SQL，不用它的 migrate 包（会链接 MySQL 与 SQLite 驱动）。
  - 否决：
    - 在写事务内由 OpenFGA 判定：它不能在调用方的事务或快照中求值，也没有 zookie；contextual tuples 只能增加
      关系，表达不了撤销。
    - 自写 SQL 求值并保持"以后可换成引擎"：层级不会自然加深，替换不会发生，结果是维护一个自研权限引擎。
    - cedar-go：求值器成熟，但"请求适用哪些绑定"的实体加载要自己写，等于半个关系引擎；稳定 API 没有部分
      求值，list 只能逐对象。
    - 整体替换的 IAM policy（GCP 形态，`GET/PUT …/iamPolicy`，etag 读改写）：多个修改方并发写时冲突；
      Terraform 难以表达，GCP 的 provider 为此提供 policy、binding、member 三种互相覆盖的资源。代价是不能原子地
      整体替换一组授权，homelab 中罕见。
    - AWS 式策略文档（Action、带通配符的 Resource 与 Condition 附着在身份或资源上）："谁能访问 X"成为策略
      分析问题（AWS 用 SMT 求解），而投射到各后端恰恰要回答它；通配符与条件也不是关系，用不了 ListObjects
      与 ListUsers。其表达力服务于大规模多账号委派，homelab 用不上。
    - 检查前等待投射追上（用 revision 自造 zookie）：投射停住时所有请求被拒，包括来修复问题的管理员；
      homelab 主体少，撤销后立刻放入敏感对象的场景罕见。以后需要时可作为检查前的一道闸加入，不改 API 与数据。
- 执行：每个操作要求的权限是一张表（`internal/controlplane/server/authorize.go`），没有条目的操作被拒绝。
  - 检查发生在读取任何数据之前，对象由请求路径确定，结构关系作为 contextual tuples 传入：没有权限时返回 403，
    不论对象是否存在（同 k8s 与 GCP），有权限时才可能得到 404。
  - 项目只由平台 admin 创建与删除：项目是授权边界，项目 admin 不能删除自己的项目（同 k8s namespace）。
    LoadBalancerBackend 不能单独授予，读写按项目的 view 与 edit；`service` 可以读取。管理角色绑定要求项目或平台的
    admin，授予单个对象的绑定也由项目 admin 管理。
  - 部署方声明的管理员（如 `group:ayatori-admins`，部署时配置）拥有全部权限，不经授权引擎，也不是
    角色绑定、不能经 API 撤销（同 k8s 的 `system:masters`）。由此解决第一个平台 admin 从何而来，并在投射停住
    或引擎出错时仍能修复；其他主体在引擎出错时被拒绝（fail closed）。否决一次性写入绑定的 bootstrap 命令：
    命令式步骤，锁死后要重新执行。
  - watch 对每个事件检查当前权限。对象移除时授予它的绑定一并删除，检查不再通过，所以删除事件还推送给在
    本条流中看到过该对象、或开始时可见的调用方。只凭对象级绑定可见的调用方若在断线期间对象被移除，续传
    收不到删除事件，要靠重新 list 发现；有项目级权限的调用方（Agent、cloud-provider）不受影响。
- 审计：每次写入与其审计记录在同一事务中提交（`internal/controlplane/resource/audit.go`）：资源层的写操作要求
  ctx 中带有审计上下文，没有则拒绝。授权拒绝（包括 list/watch 按对象的拒绝），以及通过授权但失败的写入，在单独的
  事务中记录。成功的读取与未认证的请求不记录（维护者选择；GCP 的 Data Access 日志默认关闭，401 没有主体，
  入表后任何人都能把表撑大）。
  - 内容：主体与 token 中的组、operationId、target、结果、允许的依据（部署方声明的管理员或角色绑定）、检查的
    权限、HTTP 状态码。写入还记录 revision 与写入的对象，删除时为最后状态：变更日志会压缩，被撤销的绑定仍能
    查到角色与主体。控制面自己的写入（收敛循环写 status、最终移除）的主体是 `system:control-plane`；没有改变任何
    对象的写入（status 未变）不记录，否则每次重试都留下一条。
  - 每条记录属于请求对象所在的范围：项目本身在平台，项目中的对象在项目，与 list 不跨项目一致（维护者选择，
    否决让平台日志包含全部记录）。读取：`GET /v1/platform/auditlog`（平台 admin）与
    `GET /v1/projects/{p}/auditlog`（项目 admin，模型中的 `can_read_audit`），最新的在前，可按主体、对象与
    时间过滤；按对象过滤也匹配写入的对象，所以能找到创建某个绑定的记录（绑定的 id 在创建时才产生）。授权先于
    存在性检查，项目删除后平台 admin 仍能读取它的记录。
  - 分页采用 AIP-158（`pageSize`、`pageToken`、`nextPageToken`），也是以后列表分页的约定。
  - 保留期默认 400 天（同 GCP Admin Activity 审计日志），可在部署时配置；主进程启动时与每小时删除过期记录。
  - 其他系统接入（方向，维护者确认，接口形态待讨论）：审计存储留在控制面，主体与读取权限都以 Ayatori 为准。
    Ayatori 做授权决策的系统（如以后作为 zot 的 token 服务）在决策时审计，与本节相同；自带授权的系统（OpenBao）
    与数据面日志在源头本地落盘，由转发器经摄取 API 写入，格式映射在控制面按来源实现。任何系统都不直接读写控制面
    的数据库：iam-login 用自己库中的 outbox 调摄取 API。OpenBao 只用 file audit device：socket 设备的目的地不可用
    时 OpenBao 挂起全部请求（https://openbao.org/docs/audit/），审计的故障会变成 secret 服务的故障。

### LB 主机与 Agent

LB 主机（`/v1/platform/loadbalancerhosts`）属于平台。status 的内容与删除时由 agent 清空本机配置沿用 ADR-0022，
以下几点不同：

- 由 agent 自行注册（`POST …/{name}:register`，维护者选择，2026-12-19 改定）：部署方以 `--loadbalancer-host-agent-id`
  给出 SPIFFE ID 模板（如 `spiffe://ddupan.top/node/{host}/ayatori-lb-agent`），SPIFFE ID 等于模板代入主机名的
  调用方可以注册这一台主机，agent 即调用方；模板以外没有谁能创建主机，平台 admin 也不能。准入是给 agent 签发
  这个 SPIFFE ID 的 SPIRE 条目：它由平台在 git 中声明（homelab-infra），在控制面再声明一次主机只是重复同一事实
  （ADR-0022 中「批准就是准入」的同一思路）。spec 只有 agent，不可修改；一个 SPIFFE ID 只属于一台主机。注册是
  幂等的：同名主机已由同一 agent 持有（包括删除中）时原样返回，不写入；名字或 SPIFFE ID 已属于另一台主机时
  409（只在模板改过后出现）。agent 启动时注册一次，成功前退避重试，之后才跟随分配（与 kubelet 注册 Node 相同）；
  运行中主机被移除后不再注册，重启后才会。
  - 最初的选择是由平台 admin 声明、否决自行注册，理由是 CRD 时代的代价：要授予每台主机创建主机对象的权限，
    再用准入策略收窄到同名对象；ADR-0022 的客户端证书也无法吊销，删掉的对象会被仍在运行的 agent 重新注册。
    native 控制面里收窄只是授权中的一条规则（名字由调用方的 SPIFFE ID 决定，不经授权引擎），JWT-SVID 短期有效、
    删除 SPIRE 条目即收回身份，这两点不再成立；而声明要求每台主机由人经 API 操作一次，provider 与 CLI 也都要为它
    增加资源。
  - 退役：先删除 SPIRE 条目（agent 在 JWT-SVID 过期后失去身份），再删除主机，agent 已停时用 `force`。条目仍在时
    删除主机，agent 清空本机配置后主机移除，agent 重启后会重新注册。
  - 审计中注册的允许依据是 `agentIdentity`。注册后的 `agent` 关系与其他授权事实一样经投射生效，agent 随后的
    读取在生效前得到 403，跟随分配按中断退避重试。
- 权限来自注册，不是角色绑定：投射把 agent 写成主机上的 `agent` 关系（模型中的 `loadbalancerhost`）。agent
  读取主机、写 status 与心跳；平台 admin 读取、列出与删除，但不能代替 agent 报告。移除主机即收回 agent 的
  权限，所以退役不再要求先停 agent（ADR-0022 中删掉的对象会被仍在运行的 agent 重新注册）。
- 在线状态：`POST …/{name}:heartbeat` 只更新最近心跳的时间，不产生 revision、变更与审计记录；`agent.connected`
  在读取时按心跳超时（`resource.AgentStaleAfter`）算出（维护者选择）。否决 ADR-0022 照搬 node lifecycle
  controller、在 Lease 过期时由控制器改写 status：status 因此只有 agent 一个写入方，失联也不必是一次写入。
  与当前相同的 status 报告不写入。
- 删除不用 finalizer：删除请求让主机进入删除流程，agent 清空本机配置后报告 `purged`，主机在这次写入的同一
  事务中移除。主机不可达时，平台 admin 以 `?force=true` 立即移除（维护者选择；否决只在心跳超时后才允许强制：
  重新部署时要等满超时）。审计中，强制移除是管理员写入的删除（变更类型 `DELETED`），普通删除只是开始删除
  （`MODIFIED`）。
- 期望配置：agent 不读 LoadBalancer 与 LoadBalancerBackend，而读主机的分配（`GET …/{name}/assignments` 与
  `…/assignments:watch`）：全部项目中未在删除的 LoadBalancer，引用的 LoadBalancerBackend 已展开，digest 由服务端用
  `Snapshot.Digest` 算出（维护者确认）。agent 因此不需要任何项目的权限。删除中的 LoadBalancer 不再分配，agent
  按它移除孤儿配置的方式清理；主机删除中时 list 带 `purge`、watch 推送 `PURGE`，分配是 agent 唯一的期望状态
  来源（维护者选择；否决 agent 轮询自己的主机看删除：要等一个周期，且期望状态分在两处）。分配不另存一份：
  watch 跟随 LoadBalancer、LoadBalancerBackend 与主机的变更，对每个变更读出受影响的分配的当前状态推送，事件因此是幂等的；
  同一 revision 的多个事件只有最后一个带 id，重连不会跳过其余的。主机移除或调用方不再有权限时流结束。
- LoadBalancer 的 status：收敛循环只写确认过的 hostname；conditions（Programmed、ResolvedRefs、EndpointsReady、
  Degraded，沿用 CRD 的语义）与各端口的成员数在读取时由聚合按主机报告与 LoadBalancerBackend 判定，各主机上的明细只在主机的
  status 中（维护者选择）。否决由收敛循环写入：同一事实存两处，每次健康翻转都是一次 revision 与审计记录。判定不是
  对象的变更，watch 因此在主机报告、LoadBalancerBackend 变更时，以及每隔 `server.Options.StatusResync`（心跳超时没有变更）
  重新判定项目中的对象，推送 status 与这条流上送出的不同的；流不知道 list 给出过什么，第一次判定会推送一次。
  在流的位置之后改过的对象不在重新判定中推送：它自己的变更随后送达，先推送会让客户端在 ADDED 之前看到 MODIFIED。
- VIP 释放：删除中的 LoadBalancer 在每台主机都报告不再有它的配置、DNS 记录也删除之后才移除，VIP 随之释放。删除
  中的主机也参与：清空本机配置之前它仍可能宣告 VIP（CRD 实现中不参与）。失联的主机同样阻止释放，由平台 admin
  强制移除主机解除。收敛循环不订阅主机的变更，删除中的对象按复查间隔重新判定。
- lb-agent：在 agent 中抽出控制面端口（`Desired` 与 `Run`），Kubernetes 与 native 两个实现由本地配置选择，
  收敛与报告的逻辑共用。native 实现以 `sdk` 的 `FollowLoadBalancerHostAssignments` 跟随分配（reflector 式：
  中断后退避，从最后收到的 revision 继续 watch，410 时重新 list）；第一次 list 成功前不清理配置。主机移除后
  同名重建是新的集合，从旧主机的 revision 开始的 watch 返回 410：否则续传收不到新主机已有的分配。本机配置一致时原样报告分配给出的摘要：分配中
  补上了缺省值（HTTP 检查的期望状态码），agent 按分配重新计算会得到不同的摘要。agent 在本机收敛成功一轮
  之前不写 status、不发心跳：控制面把空报告当作已没有配置，失联则保留 VIP。

## 验证：LB PoC

LoadBalancer 是第一个完整的资源，覆盖了事务（VIP 分配、删除顺序）、引用（`backendRef`）、按身份写入
（Agent 只写自己的 Host）、外部主体（cloud-provider 的 SPIFFE 身份）、watch 与恢复、外部后端收敛。

LB 测不到按对象过滤 Agent 的读权限（首版每个 LB 落地到全部 Host），改由用户与 cloud-provider 的项目可见性
测试 list 过滤；Agent 按节点过滤留给 compute 迁移时验证。

**native 纵向切片**：Go 主进程（API、PostgreSQL、授权、审计、workqueue、broker、LB 聚合），powerdns
reconciler 子进程（HAProxy 由各主机的 lb-agent 在本机收敛，ADR-0022），现有 lb-agent 只换 API 客户端（先在 agent 中抽出"读期望配置、写观察
状态"的端口；现在它直接依赖 controller-runtime 的 cache、`client.Reader` 与 status apply），以及用
Terraform provider 声明一个 LB。

**A 侧对照**：在 envtest 上验证 webhook authorizer + selector 授权能做到什么程度，不做全量移植。

**判定标准**：

1. 事务：并发创建指定相同 VIP 的 LB 只有一个成功；删除顺序在事务与状态机中表达，无 finalizer。
2. 可见性：越权对象在 list 与 watch 中均不可见；撤销在投射完成后生效，之后 watch 对每个事件的检查拒绝，
   投射停住时滞后指标上升。
3. broker 契约（以后换事件来源时作为 contract test 复用）：断线续传、revision 过期后重新 list、并发写入下
   不漏不乱。
4. 恢复：现有 `internal/loadbalancer/**/*_integration_test.go` 覆盖的 Agent 重启、后端结果不确定等场景在
   新 API 上通过；另加主进程 reconcile 中途重启，子进程卡住、崩溃、执行中被杀。
5. 代价：按类别统计代码量——胶水层、Kubernetes machinery 的替代、领域与 adapter（应基本为零）；lb-agent
   改动单独统计。参照现状：LB controller 约 820 行（不含测试）、bootstrap 约 100 行、VAP 44 行。

任一事务或可见性标准不成立，本 ADR 不定案，回到备选 A 重新评估。

**授权引擎 PoC 结果**（2026-12-03，`internal/controlplane/authz` 的集成测试，按种子生成假数据）：

- 语义：8 个项目 × 25 个 LB、30 个用户、6 个组、8 个 workload；31,616 个（主体, 权限, 对象）组合与按设计
  语义直接计算的期望值逐项一致。改动模型中的继承（平台 admin、项目 view 到 LB）会被测出。
- 项目内 list 延迟：上述规模下，有项目级权限 p50 约 1ms；只有对象级绑定 p50 约 2.5ms。十倍规模（5,000
  个 LB，每项目 100 个）下只有对象级绑定 p50 约 3ms、p95 约 5ms，结果完整。BatchCheck 100 个对象约 0.5–0.8s，
  瓶颈是每次检查的查询扇出，增加连接数无改善。
- 截断：跨项目按 `can_get` 做 ListObjects 时，能读多个大项目的主体会超过默认上限（平台 admin 在十倍规模下
  只拿到 5,000 个中的 1,000 个，不报错）；Engine 把它报告为错误。按 `granted` 列出则不受影响。
- 撤销：删除 tuple 后下一次检查即拒绝（OpenFGA 默认不缓存）。
- 代价：strip 后的二进制 19.7MB → 31.3MB；新增直接依赖 openfga、openfga/api、openfga/language。
- 测量条件：本机 Docker PostgreSQL，`SELECT 1` 往返约 0.12ms；生产库经网络时，查询扇出会放大延迟。

**LB PoC 结果**（2026-12-17，`dev/native-api`；native 纵向切片已全部合入，Terraform 声明 LB 见
terraform-provider-homelab 的 `homelab_ayatori_loadbalancer`）。各判定标准由下列集成测试覆盖（真实 PostgreSQL、
PowerDNS、HAProxy 与子进程）：

1. 事务：`server` 的 `TestConcurrentCreatesRequestingSameAddressOnlyOneSucceeds`、
   `TestConcurrentAutoAllocationsGetDistinctAddressesUntilPoolIsExhausted`；删除顺序见 `lb` 的
   `TestHostnameIsPublishedAndRemovedBeforeAddressIsReleased`、`TestAddressIsReleasedOnlyAfterEveryHostRemovedItsConfig`。
   控制面代码中没有 finalizer。成立。
2. 可见性：`server` 的 `TestListsShowOnlyWhatTheCallerCanSee`、`TestWatchChecksEveryEvent`、
   `TestStatusChangesReachOnlyThoseWhoSeeTheLoadBalancer`；撤销见 `authz` 的 `TestRevocationTakesEffectOnNextCheck`；
   投射停住时滞后指标上升、恢复后归零见 `projection` 的 `TestFailureHoldsTheWatermarkUntilChangesApply`。成立。
3. broker 契约：`broker` 的集成测试用与 LB 无关的类型写成，覆盖 list 后 watch 在并发写入下不漏不乱、多类按提交
   顺序、broker 重启后续传、revision 压缩或超出窗口时过期、慢订阅方被结束。换事件来源时替换其中的
   `startBroker` 复用。成立。
4. 恢复：Agent 侧的启动早于控制面可用、重启补上停机期间的增删、控制面不可达期间不清理、删除主机后清空，在
   `TestAgentFollowsNativeControlPlane` 中对 native 控制面通过。主进程侧：DNS 写入生效但应答丢失
   （`TestUncertainDNSWritesConvergeOnWhatTheZoneHolds`）、写入生效后主进程在调用返回前退出
   （`TestRestartMidDNSWriteConverges`）、DNS 不可达时跨重启保持删除中（`TestDeletionWaitsForDNSAcrossRestarts`）、
   投射在停机期间的变更（`projection` 的 `TestRestartConvergesOnChangesMadeWhileStopped`）。子进程卡住、崩溃、
   随父进程退出见 `dnsplugin` 的集成测试。成立。
5. 代价（非空且非纯注释的行，不含测试、生成代码与测试夹具包；按目录与文件归类）：

   | 类别 | 行数 | 内容 |
   |---|---|---|
   | Kubernetes machinery 的替代 | 3,056 | 存储与变更表、broker、workqueue、认证、授权与投射、审计、角色绑定、项目、子进程框架 |
   | 胶水层 | 1,023 | HTTP 处理与转换、装配、主进程参数 |
   | LB 在控制面的部分 | 1,482 | LoadBalancer、LoadBalancerBackend、LoadBalancerHost 的存储与 status 判定、assignments、watch、收敛循环 |
   | 领域与 adapter（`internal/loadbalancer/domain`、`adapter`） | 0 | 自分叉点以来没有改动 |
   | 客户端 SDK | 1,007 | 取代 client-go 的那部分用法 |

   另有 OpenAPI 描述 1,428 行（客户端与服务端由它生成）。lb-agent 改动（不含测试）为 +584/−191 行
   （diff 行数）。参照：现有 LB controller 按同一口径 682 行（含地址分配与主机），另有 bootstrap 约 100 行、
   VAP 44 行；LB 在控制面的部分约为它们的 1.8 倍，其中读取时判定 status、assignments 与 LB watch 共 587 行。
   machinery 的替代由之后的资源共用。

**A 侧对照结果**（2026-12-17，`hack/aside` 的集成测试）。条件：envtest 的 kube-apiserver 1.37，结构化授权配置
（`AuthorizationConfiguration` v1）中 webhook 在 RBAC 之前，只接 LoadBalancer 所在的 API group、不缓存决定、
失败即拒绝；webhook 是一张内存授权表（alice 能读 team 中的哪些 LB），按 KEP-4601 读取请求带来的 field selector。
项目对应 namespace，项目级授权沿用 RBAC，未另测。

- list：不带 selector 的 list 只能整体拒绝（403）。authorizer 对一次请求只给允许或拒绝，不能过滤结果；native
  返回调用方能看见的那部分。
- selector：`metadata.name=web` 被允许并只返回 web。field selector 没有集合运算：`metadata.name in (web,api)`
  无法解析，webhook 收不到 selector，请求被拒绝（管理员则得到 400）；逗号是"且"，两个名字同时成立的对象不存在。
  授权了 N 个对象就要 N 次请求，且调用方必须事先知道名字，没有"列出我能看见的"。
- watch：只在建立时检查一次。撤销后已建立的 watch 继续送达事件，apiserver 不再询问 webhook；新的 watch 被拒绝。
  native 对每个事件检查（`TestWatchChecksEveryEvent`）。按默认配置 webhook 允许的决定缓存 5 分钟
  （`authorizedTTL`），新请求上的撤销也会延迟到那时；本实验关闭了缓存。

因此在对象级授权上，A 达不到判定标准 2：list 不能按授权过滤，watch 在撤销后仍可见。可能的绕法（推断，未验证）：
给每个被授权者打标签，让 label selector 表达集合，代价是授权变化要改写对象；或在 apiserver 前加一层过滤代理或
聚合 API，那就是在重做 native 的 list/watch。

**Dev 部署结果**（2026-12-19，ddupan/ayatori#111）。控制面 `dev-native-ce7ddc3`（`dev/native-api` 的 fa21a3b 加
控制面镜像 target）以 podman 容器运行在 ayatori-dev LXC，PostgreSQL 18 在同一 LXC；lb-dev-1/2 的 agent 同一提交
构建，切到 native。两台主机启动后自行注册（审计 `grantedBy=agentIdentity`），开始心跳与跟随分配。用
terraform-provider-homelab 的 `homelab_ayatori_*` 资源声明项目、后端、LB 与项目角色绑定；LB 从池中分得
10.62.1.1，两台主机配置并宣告后，经 VIP 的 HTTPS 请求返回 200。

延迟（顺序请求、单连接；客户端用 SDK 与本机 SPIFFE 身份；单位 ms，p50 / p95）：

| 操作 | 平台 admin，绕过授权引擎（1 轮） | 项目 edit 绑定，经授权引擎（3 轮的范围） |
|---|---|---|
| discovery（不认证，基线） | 0.24 / 0.42 | 0.26–0.29 / 0.62–0.67 |
| get LB | 0.96 / 3.4 | 4.5–5.7 / 12–12.9 |
| list 项目内的 LB | 1.6 / 3.2 | 2.4–3.0 / 4.6–6.6 |
| replace LB | 5.0 / 14 | 7.6–8.8 / 17.5–24.8 |
| 写入到 watch 收到该 revision | 9.3 / 26 | 17.8–22.7 / 33.9–43.9 |
| 加端口到 VIP 上可连接 | 4,002 / 4,017 | 3,992 / 4,008 |
| 删端口到 VIP 上不可连接 | 5,002 / 5,012 | 5,004 / 5,017 |

每轮 get、list、discovery 各 300–500 次，写入 50 次，增删端口 10 轮；失败均为 0。

- 授权代价（两列之差）：get 的 `can_get` 检查 p50 约多 4ms，比 list 贵：`can_get` 是对象级授予、项目继承与
  `service` 的并集，要读的 tuple 更多；list 只在项目级检查一次再在 SQL 中过滤，约多 1ms，与授权引擎 PoC 的项目级
  结果一致。watch 对每个事件检查，投递 p50 约多 9ms。
- 数据面收敛受 dataplaneapi 的 `reload_delay: 5`（homelab_loadbalancer 的配置）限制，不是控制面：写入到 watch
  最慢 62ms，其余是 HAProxy reload 的等待。
- 不能代表：规模（1 个项目、1 个 LB、十余个 tuple；规模见授权引擎 PoC）、网络（ayatori-dev 与客户端在同一台
  主机，RTT 0.05ms；PostgreSQL 走本地 socket；lb-dev 到控制面 RTT 约 0.6ms）、并发。

部署中发现并已修复：Chef why-run 在新节点上解析尚未创建的用户（homelab-cookbooks#37）、凭据脚本首次运行时
重启尚不存在的 unit（homelab-cookbooks#40）；LB 主机的声明方式改为 agent 自行注册（#117，见「LB 主机与 Agent」）。

## 迁移

1. 骨架：PostgreSQL schema 与迁移、认证、授权引擎、审计、broker、子进程框架。
2. compute 作为第一个生产资源（未进 Prod，无存量数据）；Agent 保留 libvirt 逻辑，只换客户端。
3. IAM 的项目与策略模型，第一个投射目标是 zot。
4. LB 与 Database 迁移（从 CRD 导入存量数据），cloud-provider 换客户端。
5. 退役 k0s、Flux、ESO 与 `ayatori-api`。

在定案前，compute 不再新增 Kubernetes 耦合（新的 VAP、聚合子资源、Flux 清单），已有部分保持原样。

## 结果

- 获得事务、引用完整性、按授权过滤的查询，以及单一的策略模型；Ayatori 成为 homelab 授权与审计的记录系统。
- 自行承担 watch 语义、乐观并发、审计、认证集成、API 版本与兼容、存储迁移，以及控制面 PostgreSQL 的 HA
  与备份。这正是 ADR-0001 想避免的成本，本 ADR 以上述已验证限制为接受它的理由。
- 失去 kubectl、Flux、ESO、envtest 与 controller-runtime 生态；测试改为在真实 PostgreSQL 与子进程边界上
  进行（testcontainers 或本地实例）。
- IAM 集中后，ADR-0011 中"为支持授权需拆分 Bucket 与访问授权"的理由不再成立，需复审；本 ADR 不据此
  决定 Bucket 回到 Ayatori。
- 定案时同步修订 AGENTS.md 中关于 kube-apiserver、generic-apiserver 与聚合 API Server 的约束，以及
  `docs/architecture/overview.md`、`docs/roadmap.md`。

## 待定

- registry 授权是投射到 zot `accessControl`，还是由 Ayatori 经 token 协议在请求时判定（取决于 zot 在
  `bearer.cert` 下是否只依据 token 的 access claims 授权）。
- 控制面 PostgreSQL 的部署形态与 HA。
