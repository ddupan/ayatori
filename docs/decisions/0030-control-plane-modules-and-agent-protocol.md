# ADR-0030：控制面按产品分模块，节点 Agent 协议改用 gRPC

- 状态：Proposed
- 日期：2026-12-19
- 依据：维护者讨论（"现在的代码太糙了，完全没有好的架构""要不考虑下对用户用 restful，对机器内部用 grpc？"
  "先写 ADR，再重构"）；ADR-0029 的 Dev 部署（#111）。
- 部分修订：[ADR-0029](0029-native-control-plane.md) 的「API 与客户端」（Agent 使用生成的 OpenAPI 客户端）与
  「LB 主机与 Agent」中注册、心跳、status 报告与分配的传输及 agent 的授权方式；这些操作的语义不变。
- 沿用：Database 模块重构的约定（2026-10-01）：不设只做转发的 application 层；只为可替换的后端定义接口，
  接口由消费方声明。理由见「数据访问不定义接口」。

## 问题

### 结构

ADR-0029 的纵向切片按技术层切包，边界不清：

- 一种资源分散在 `resource`、`server`、`lb`、`projection`、`app` 五个包里。Database、VirtualMachine 进来时每个包
  都要改。
- `resource.Store` 是所有资源的记录系统：持久化、不变量、变更记录与审计写入混在一个类型里。每种资源各写一遍
  相同的生命周期：锁行、If-Match、删除中拒绝、spec 未变不写、generation 加一、写变更（对照
  `ReplaceLoadBalancer` 与 `ReplaceLoadBalancerBackend`）。
- 领域逻辑在传输层：分配的计算与 PURGE（`server/assignment.go`）、读取时判定 status 并按授权过滤的重新推送
  （`server/loadbalancer_watch.go`）直接写在 ogen 生成的类型上。
- 授权规则以 ogen 的 operation 为键（`server/authorize.go` 的 `rules`），审计也在这一层的中间件里，策略因此
  绑在传输上。

换传输或增加第二种传输时，授权、审计与 watch 的逻辑都要再写一遍。

### 两类调用方共用一个契约

- **公共资源 API**：人（CLI）、Terraform provider、cloud-provider 等，按项目与角色绑定授权，面向资源做 CRUD 与
  watch。
- **节点 Agent 协议**：lb-agent，以后还有 Compute Agent（ADR-0016 的控制台、电源、换盘）。调用方是平台的一部分，
  按部署时给定的 SPIFFE ID 模板授权，操作是会话式的：注册、心跳、跟随分配、报告状态；Compute 还需要双向字节流。

两者现在共用 OpenAPI 契约与同一个监听，带来三个问题：

- Agent 端点（`:register`、`:heartbeat`、`assignments:watch`）出现在公共契约中，两者的兼容义务互相牵连。
- Agent 的权限其实就是它的身份，却要经投射写进授权引擎才生效。注册后到投射生效前，agent 的读取会得到 403
  （ADR-0029 已记录）。
- 双向字节流在 OpenAPI/SSE 中无法表达，ADR-0029 只写了"含 Upgrade 流"。

## 备选

结构：

1. **保持按层切包，只拆大文件。** 否决：问题在边界，不在文件大小，授权与审计仍然绑在传输上。
2. **按产品分模块，资源生命周期由通用存储实现一次。** 采用，见下文。

协议：

- **A. 全部 OpenAPI（现状）。** 在 Dev 上能用，但上面三个问题都还在。
- **B. 单一 protobuf 契约，经 Vanguard 或 grpc-gateway 转码出 REST。** 否决。Vanguard 只在流式那一侧是
  `google.api.HttpBody` 时才能经 REST 承载流式方法，也不支持双向流（vanguard-go 文档 "Streaming over REST"）。
  公共 API 的类型化 SSE watch 会退化成字节流，REST 的形状也要受转码规则约束。
- **C. 公共 API 保持 OpenAPI，Agent 协议改用 gRPC。** 采用。
- **D. Agent 协议用 connect-go。** 它的好处是让 gRPC 与 REST 共用一个 `net/http` 监听，但 Agent 本来就要
  独立监听（见下文），这个好处用不上，还要新增依赖。改用 grpc-go：它已经是依赖（dnsplugin 经 go-plugin），
  go-spiffe 的 `spiffegrpc/grpccredentials` 直接提供 mTLS 凭据与 `PeerIDFromContext`。

## 决策

### 模块

- **按产品（限界上下文）分模块**：
  - `iam`：项目、角色绑定、授权模型与投射、审计查询。
  - `loadbalancer`：LoadBalancer、LoadBalancerBackend、LB 主机、分配、收敛循环。
  - Database、Compute 迁入时各成一个模块。
- **平台内核**不属于任何产品：存储与变更表、broker、收敛框架、认证、子进程框架。
- **模块内分四部分：**
  - **领域**：纯类型与规则，包括校验、不可变字段、删除前置条件、status 判定和分配计算。不依赖 PostgreSQL、HTTP
    或生成的 API 类型。LB 继续使用 `internal/loadbalancer/domain`。
  - **操作**：模块对外的入口，每个操作在一个事务中完成授权、读写、变更记录与审计。调用方以 `Principal` 表示；
    操作需要哪个授权关系由操作自己声明，不由传输声明。watch 也是操作，给出的是已按授权过滤的领域事件流。
    操作读出事实交给领域判断，再经 DAO 写回，自己不写 SQL。操作之上不再设只做转发的 service 层。
  - **DAO**：每种资源一个具体类型，放这种资源的 SQL，包括表与列、行的扫描、约束冲突到领域错误的映射。它只返回
    事实与领域类型，不做策略判断。DAO 接受操作传入的事务，事务边界由操作决定：一个操作要在同一个事务里跨多种
    资源读写，并写入变更记录与审计。实质上就是 repository，只是不定义接口，理由见下文「数据访问不定义接口」。
  - **传输适配**：REST（ogen 生成的 handler）与 Agent（gRPC）只做解码、调用操作、编码和错误映射，不含授权判断与
    领域逻辑。schema 层面的输入检查由各自的边界完成（ogen 按契约校验，gRPC 适配把 protobuf 解析成领域类型），
    领域不重复。
- **通用存储**：每种资源仍是一张表，保留外键与唯一约束（VIP 唯一性靠它们保证）。生命周期由内核实现一次：锁行、
  If-Match、删除中拒绝、spec 未变不写、generation、变更记录。DAO 用它完成这些步骤，每种资源只提供策略：校验、
  不可变字段、能否删除。参照 kube-apiserver 的 generic registry（`registry.Store` 加上每种资源的 strategy）。
- **依赖方向**：传输 → 操作 → 领域，操作 → DAO → 内核的存储。领域不 import DAO 与存储，内核不 import 任何
  模块，模块之间只经对方的操作交互。用 golangci-lint 的 depguard 规则检查，不靠约定。

### 数据访问不定义接口

操作直接使用具体的 DAO，不为它定义 repository 接口。接口常见的三个理由在这里都不成立：

- **换存储。** ADR-0029 选 PostgreSQL 就是为了它的保证：写入与变更记录同一事务提交、锁行、唯一约束与外键。
  这些是语义的一部分，接口换不掉它们，只会把它们藏起来，让调用方以为任何实现都行。真要换存储就是重写。
- **不连数据库也能测。** 存储语义按仓库规则在真实 PostgreSQL 上测。假实现要模拟事务、锁与约束冲突，会像
  fake client 一样与真实行为漂移。纯规则在领域里，不碰存储，本来就能直接单元测试。
- **领域不依赖基础设施。** 这靠领域完全不调用存储来保证，不需要依赖倒置，并由 depguard 检查。

再加上事务要跨多种资源共享，按聚合定义的接口还需要一层 Unit of Work 抽象，每个接口又只有一个实现，删掉后
复杂度随之消失，只是转发。Database 模块删掉的 Resources/Record 中间层就是这种东西（2026-10-01）。

接口只放在变化可能发生的地方，由消费方声明：DNS 等外部后端（已有 dnsplugin 的子进程边界）、数据面、broker
的事件来源（ADR-0029 的 contract test 接缝）。出现第二种记录存储，或某类数据要放到 PostgreSQL 之外时，再按
具体需要声明接口。

### Agent 协议

- **契约**：protobuf 放在 `api/agent/loadbalancer/v1`（包 `ayatori.agent.loadbalancer.v1`）。用 buf 生成与
  lint，CI 中对基线分支做 `buf breaking`。Compute Agent 另起 `ayatori.agent.compute.v1`：每个产品一个服务，不做
  统一的 Agent 服务。
- **监听**：Agent 协议有独立的端口，强制 mTLS。参数沿用 kube-apiserver 的风格：`--agent-bind-address`、
  `--agent-secure-port`。
  - 服务端出示控制面自己的 X.509-SVID，从本机 Workload API 取得并自动轮换（`workloadapi.X509Source`）。
  - Agent 按配置的控制面 SPIFFE ID 校验服务端，不再依赖内部 CA 与 DNS 名称。
  - 公共 API 的监听、证书与认证方式（OIDC、workload 的 JWT-SVID）不变。
- **认证与授权**：
  - Agent 不经授权引擎。对端的 X.509-SVID 按 `--loadbalancer-host-agent-id` 模板反解出主机名，请求里不再带
    主机名；不符合模板的身份在握手后即被拒绝。
  - 注册之外的操作要求主机存在，并且主机的 `agent` 等于对端身份。这在操作的事务中判定，不经投射，注册后立即
    生效。
  - `loadbalancerhost` 上的 `agent` 关系从授权模型中删除。
  - 审计记录 Agent 的写入时，允许依据都是 `agentIdentity`。
- **操作**（语义沿用 ADR-0029「LB 主机与 Agent」，只换传输）：
  - `Register`（一元）：幂等注册。
  - `Heartbeat`（一元）：只更新最近心跳时间。在线状态不用流是否连着来判定：控制面有多个副本时，一条流只连到其中
    一个，在线状态必须落在共享存储里。这与 kubelet 把 Lease 和 watch 分开是同一个道理。
  - `ReportStatus`（一元）：与当前相同的报告不写入。
  - `WatchAssignments`（服务端流）：请求带上次收到的 revision。没带，或该 revision 已不在保留范围内时，流先给出
    全量快照（主机删除中时给出 PURGE），以一个标记事件结束快照，之后是增量。客户端因此不需要 list 加 410 的重试
    路径，参照 Kubernetes 的 WatchList（KEP-3157，`sendInitialEvents`）。
  - 只有需要双向字节流的产品（Compute 的控制台）才引入双向流，LB 不用。
- **存活检测**：服务端与客户端都开启 HTTP/2 keepalive，服务端设置执行策略。断开的 TCP 由 keepalive 发现，而不是
  等到心跳超时。
- **版本**：ADR-0024 的偏差规则同样适用于 Agent 协议：控制面兼容落后一个 minor 的 agent。protobuf 包内只做
  兼容修改，由 `buf breaking` 检查；不兼容的修改开新的包版本（`v2`），旧包至少再保留一个 minor。
- **从公共契约中删除 Agent 端点**：删除 `:register`、`:heartbeat`、`PUT …/status`、`…/assignments` 与
  `…/assignments:watch`。LB 主机在公共 API 中只保留平台 admin 的 list、get 与 delete。SDK 删除
  `FollowLoadBalancerHostAssignments`；agent 改用生成的 gRPC 客户端。

## 迁移

native 控制面尚未发布，在 `dev/native-api` 上直接替换，不走 expand/contract。

1. **结构重构**，不改行为，集成测试不改：
   - 拆成内核、`iam`、`loadbalancer` 三部分，建立通用存储与策略，SQL 移入各资源的 DAO；
   - 把授权与审计移入操作，把 watch 逻辑移出传输层；
   - 加上 depguard 规则。

   按模块拆成多个 PR，每个 PR 都保持全部集成测试通过。
2. **Agent 协议**：
   - 加入 proto 与 gRPC 适配，开启控制面的独立监听；
   - lb-agent 切换到新协议，公共契约删去 Agent 端点；
   - homelab-cookbooks 增加端口与参数，homelab-infra 更新 policy。

   在 Dev 上先部署控制面、后部署 agent。中间这段时间 agent 跟随中断，但不清理配置，VIP 继续宣告（ADR-0029 已
   验证这一恢复行为）。
3. **补集成测试**：mTLS 拒绝错误的服务端身份与模板以外的客户端身份；快照与续传，包括 revision 过期；keepalive
   发现断开的连接。

## 结果

- 新资源只改自己的模块与公共契约，授权、审计与生命周期各只有一处实现。
- 两套契约与生成链（OpenAPI/ogen、protobuf/buf），两条认证路径（公共：OIDC 与 JWT-SVID；Agent：X.509-SVID）。
- Agent 注册后立即可用，ADR-0029 中注册后到投射生效前的 403 窗口消失。
- 控制面多一个端口。Agent 改用本机 Workload API 的 X.509-SVID，已有的 SPIRE 条目不需要改。

## 待定

- Compute Agent 的控制台中继是走 Agent 协议的双向流，还是沿用 ADR-0016 的方式：随 Compute 迁入 native 时决定。
