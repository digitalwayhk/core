# 模型层与持久化边界

模型层是需求落地的第一层。设计 API 前先完成数据生命周期分类（判定表见 [SKILL.md](SKILL.md)），再选择框架结构体，最后决定访问路径。

## 先按数据生命周期分类

| 分类 | 业务判断 | 典型例子 | 数据与管理特性 |
| --- | --- | --- | --- |
| 基础资料 Model（主数据/原数据） | 相对稳定；集合规模、增长速度可预期；被其他业务长期引用 | 商品、商户/供应商、订单类型、支付类型 | 稳定 ID/Code、启用/禁用、引用保护；被引用后通常不允许物理删除 |
| 业务事实 Model | 必须依赖一个或多个基础资料 ID；由用户业务事件持续产生；数量无上限、增长频率不可预知 | 订单、支付流水、库存流水、结算记录 | 幂等创建、状态机、不可任意编辑/删除；需要分页上限、索引、归档/分区及按需高吞吐写 |

"基础"描述的是数据生命周期，不是继承层级，也不等于 Go 类型名中出现 `Base`。推荐继承树：

```text
entity.Model
└── ServiceModel               # 数据库名、TraceID、租户、DataAction 等公共能力
    ├── BaseDataModel          # 基础资料支路
    │   ├── Product
    │   ├── Supplier
    │   └── OrderType
    └── BusinessModel          # 业务事实支路
        ├── Order              # ProductID/SupplierID/OrderTypeID
        └── PaymentRecord      # OrderID/PaymentTypeID
```

两条支路必须分开：具体模型不能跨支路继承，`BusinessModel` 不能继承 `BaseDataModel`。相同的数据库名、TraceID 等放在中性的 `ServiceModel`，不要把它称为基础资料。基础资料 Manage 可提供 CRUD、启停和引用删除保护；业务 Manage 默认只提供 View/Search，新增来自业务 API，状态变化通过受控命令，禁止通用 Edit/Remove 绕过状态机。

业务事实必须保存关联基础资料的 ID；为保证历史可审计，还应按业务需要保存名称、编码、成交价等快照。基础资料后续改名不能改变历史订单。若 Product 同时承担无限增长的库存或价格历史，应拆成 `Product` 基础资料与 `InventoryRecord`/`PriceRecord` 业务事实。

Outbox、Inbox、审计日志属于基础设施/技术记录，可使用独立 store/audit 支路；它们不是第三种业务主数据，也不能用来取消上述业务域两分法。

Core 自身的 `smodels.ManageRoleModel`、`ManageRolePermissionModel`、`ManagePrincipalModel` 与 `ManagePrincipalRoleModel` 是同一个 Manage 授权控制面模型集合，也不属于消费方业务域的基础资料/业务事实两分法。角色和管理员主体都以不可变 `Code` 为公开稳定键；权限以结构化的 `RoleCode + Service + Path + Command` 唯一行保存，主体角色关系只保存 `PrincipalCode + RoleCode`，均不引用数据库 ID。内置 `core.system_admin`、`core.viewer` 的权限动态计算，不创建权限明细。消费方不要重复建立管理员用户/角色表，也不要按业务服务拆分这些控制面模型；完整边界见 [auth-casdoor-and-admin.md](auth-casdoor-and-admin.md) 与 `examples/09-admin-manage-rbac`。

## 再选择框架结构体

`entity.Model` 是中性、最小持久化根，不代表"业务 Model"。新业务应把它包装进服务公共基座，再建立两条语义支路；不要让 Product 和 Order 都直接嵌入框架根而失去分类：

```go
type ServiceModel struct {
	*entity.Model
}

type BaseDataModel struct {
	*ServiceModel
}

type Product struct {
	*BaseDataModel
	Name  string
	Price decimal.Decimal
}

func NewProduct() *Product {
	return &Product{BaseDataModel: &BaseDataModel{
		ServiceModel: &ServiceModel{Model: entity.NewModel()},
	}}
}

func (own *Product) NewModel() {
	if own.BaseDataModel == nil || own.ServiceModel == nil || own.Model == nil {
		fresh := NewProduct()
		own.BaseDataModel = fresh.BaseDataModel
	}
}
```

示例 01 的直接嵌入只用于展示最小框架机械能力；同时具有基础资料与业务事实的新项目，以示例 03 的分支结构为准。

具有稳定唯一 `Code`、`Name` 和资料状态语义的基础资料可以使用 `entity.BaseModel`；`BaseModel.GetHash()` 基于 Code。业务事实不要为了复用 State/Code 字段而继承 `entity.BaseModel`：单据可选 `entity.BaseOrderModel`，只追加记录可选 `entity.BaseRecordModel`，其他业务事实从项目 `BusinessModel`/`entity.Model` 建模。

| 框架结构体 | 含义 | 常见业务分类 |
| --- | --- | --- |
| `entity.Model` | 中性最小持久化能力 | 两类的公共根或简单模型 |
| `entity.BaseModel` | Code/Name/State 的资料能力 | 基础资料 Model |
| `entity.BaseOrderModel` | UserID/TraceID、单据不可删除 | 业务事实 Model（单据） |
| `entity.BaseRecordModel` | 只写、不可修改删除 | 业务事实或技术审计记录 |

各基类的校验语义以当前实现为准，不要按名字猜：

| 结构体 | `AddValid` | `UpdateValid` | `RemoveValid` |
| --- | --- | --- | --- |
| `entity.Model` | 恒返回 nil（无校验） | 恒返回 nil | 恒返回 nil |
| `entity.BaseModel` | 要求 ID 非零且 Code 非空 | 要求 Code 非空 | 拒绝 `State > 0` |
| `entity.BaseOrderModel` | 要求 TraceID 与 UserID 非空 | 同 Add | 恒拒绝（单据不能删除） |
| `entity.BaseRecordModel` | 要求 TraceID 非空 | 恒拒绝（数据不能修改） | 恒拒绝（数据不能删除） |

所以"框架会帮我校验 Code"只在 `BaseModel` 及其子类成立；直接嵌 `entity.Model` 的模型必须自己实现 `AddValid`/`UpdateValid`。

先做业务分类，再选结构体；不得从结构体名称反推分类。嵌入指针必须在显式构造器和 `NewModel()` 中初始化：前者供业务代码使用，后者供 `ModelList` 反射创建实例。

## 哈希表达业务唯一性

`GetHash` 不是随机值，应表达真实的业务唯一约束：

- 商品以规范化后的名称生成哈希，因此名称不能重复。
- 订单以 `UserID + ProductID + CreatedAt(UTC 秒)` 生成哈希，因此同一用户同一商品每秒只能创建一次订单。
- 时间参与哈希时，保存值和哈希值必须使用同一精度，不能一个保留纳秒、一个截断到秒。

数据库唯一约束是并发下的最终防线，`AddValid`/`UpdateValid` 仍应提前返回清晰的公开业务错误：

```go
func (own *Product) AddValid() error {
	return own.validate(true)
}

func (own *Product) UpdateValid(_ interface{}) error {
	return own.validate(true)
}
```

校验应同时覆盖字段格式、数值范围和业务唯一性。公开错误使用框架的类型化公开错误，不直接暴露数据库错误文本。

Core 的 OLTP 写边界会把 GORM `ErrDuplicatedKey`、MySQL 1062，以及 SQLite
unique/primary-key constraint 的稳定驱动错误统一映射为 Conflict / HTTP 409 /
`record already exists`。原始驱动错误仍作为 cause 保留，未知持久化错误统一映射为安全的
Internal / HTTP 500。不得用字符串包含判断新增数据库分类；扩展正式支持的数据库时必须使用
驱动错误类型或 GORM 稳定哨兵并增加 `errors.Is` / `errors.As` 回归测试。

## 建库、建表与字段迁移由框架自动完成

**业务代码不需要、也不允许自建库表。** 这是框架能力，不是留给业务实现的空位。

### SQLite

`Sqlite` 的每个 CRUD 入口仍有防御性的 `ensureTable`，它转调 `HasTable`：查 `sqlite_master` 判断表是否存在，不存在则 `safeAutoMigrate`（`db.AutoMigrate` 加最多 3 次连接重建重试），结果进 `tableCache` 避免重复检查。错误处理路径还会在遇到 `no such table`、`no such column`、`datatype mismatch` 等错误时再次 `safeAutoMigrate` 并重试一次。但这只是底层自愈，正常服务生命周期必须在启动阶段用 `EnsureStorage()` 逐个访问全部模型，不能把首次建表推迟到请求。

默认库文件路径由 `local.GetDbPath` 决定，形如 `<工作目录>/db/<库名>/<库名>.ldb`。SQLite 默认 mmap 预算为 256 MiB/实例，可通过 `Sqlite.MmapSize` 覆盖，负值关闭；不得恢复机器级 30 GB 默认。

### MySQL

建立连接时 `ensureDatabase` 先查 `INFORMATION_SCHEMA.SCHEMATA`，库不存在则执行 `CREATE DATABASE IF NOT EXISTS`，然后 `USE`。`HasTable` 查 `information_schema.tables`：表不存在则 `Migrator().CreateTable`（并识别并发场景的 `already exists` / `Error 1050`），表已存在则 `safeAutoMigrate` 逐字段补缺失列与索引，随后按最大深度 2 处理嵌套表。`DB_FORCE_MIGRATE=true` 可跳过表缓存强制重新检查结构。

所以切换到 MySQL 不需要 DBA 预建库，也不需要迁移脚本；连上去就会自己建。

`oltp.Config.InterpolateParams` 默认false。显式true时，Core建池仅接受空值（按默认utf8mb4）或utf8mb4，其他字符集在连接前拒绝；不手工拼SQL、不同时开启GORM语句缓存。`MysqlDSN`、`SetMysqlDSN`及内部建库/业务DSN均透传该选项。它只减少驱动参数语句的协议往返，不改变事务、fsync、幂等或确认语义；参数安全和事务仍须在实际使用的数据库验证。

内部DSN构造只读配置，默认字符集/时区在局部解析，不回写调用方Config；调用方仍不得在连接使用期间并发修改配置。

MySQL共享连接池按地址、实际数据库、认证和驱动语义隔离。不同用户名/密码不得借用已认证池；原始字节无损编码，不用会替换非法UTF8的JSON作为认证身份。同配置继续复用。连接池及同步限流键是进程内不透明身份，不能解析或持久保存，也不能记录原始凭据。池容量和日志仍沿用同身份首次创建者配置。新增驱动选项时必须同步纳入共享池身份，并验证不同设置不能混池。

MySQL 运行期复用 `database/sql` 连接池句柄，每次 CRUD 前不再额外 `Ping`。连接有效性由真实 SQL 结果判定：

- 同地址、数据库、认证与驱动语义的首次建池和故障恢复按连接键合并，只发布一套池；并发调用不得各自创建池后互相替换。
- Clone 报告连接错误时只能驱逐自己仍引用的那套底层池；若其他 goroutine 已发布新池，旧 Clone 不得删除新池。
- 长期服务池不按 ConnectionManager 的查询时间主动关闭；物理空闲连接由 `database/sql` 的 `MaxIdleConns`、`ConnMaxIdleTime` 和 `ConnMaxLifetime` 管理。

- 非事务只读遇到连接级错误时，驱逐失效句柄、重建连接并且最多重试一次。
- 写入的提交结果可能不确定；框架只驱逐失效句柄并返回原错误，不自动重放。上层只能在稳定业务幂等键下决定是否重试。
- 活动事务已绑定专用连接，连接错误时不切换连接、不重放，由事务回滚与业务边界收敛。

不得在业务层为每次数据操作再包一次 `Ping`；这会在连接池饱和时把一条 SQL 放大成两次串行借连接。实际失败与认证口径见 `docs/codex/cases/MYSQL_PER_OPERATION_PING_POOL_AMPLIFICATION.md`。

### 触发时机

底层建表仍由一次真实数据访问触发，而不是构造 `ModelList` 时触发；服务必须把这次访问集中放进 models 组合根的 `EnsureStorage()`，并在创建/启动 Server、接受请求前执行。`entity.NewModelList[T](nil)` 只是创建列表对象。不要把 `EnsureStorage()` 放进异步 `IStartService.Start()`：该 Hook 在 Server 已运行后异步调用，不能作为建表屏障。

因此"新增字段后重启即自动补列"是指启动入口先执行 `EnsureStorage()`，成功后才启动 Server；初始化失败应终止启动，不能等请求触发或静默降级。

标准 WebServer 支持可选的 `types.IInitializeService.Initialize() error`。服务可在 `service.go` 的此方法中调用 `models.EnsureStorage()` 并绑定必要存储，无需 main 处理具体模型。全部此类钩子成功前不会构造监听器；原有异步 `Start()` 行为不变。失败回滚和生命周期边界见 [服务组合根](project-layout.md)。不要只定义同名 `EnsureStorage()` 方法并假定框架会自动调用。

### 边界：不会自动做的事

| 变更 | 是否自动 |
| --- | --- |
| 建库、建表 | 是 |
| 新增列、新增索引 | 是 |
| 删除列 | **否** |
| 修改列类型、长度 | **否** |
| 新增/修改约束、外键 | **否**（迁移时显式关闭了外键约束） |
| 数据回填、数据订正 | **否** |

这些破坏性或有数据风险的变更必须走发布流程单独处理，并按 `docs/RELEASE_POLICY.md` 与废弃登记评估兼容性。

### 禁止的做法

- 写 `CREATE TABLE`、`CREATE DATABASE`、`init.sql`、`schema.sql`。
- 建 `migrations/` 目录或引入 golang-migrate、goose 等版本化迁移框架。
- 在业务代码里直接调用 GORM `AutoMigrate` 或 `Migrator()`。
- 在 Docker/Compose 里用初始化 SQL 预建业务库表。

### `models/schema` 是事务前预热，不是 DDL 层

`models/schema` 包的 `EnsureStorage()` 不是业务 DDL 层；推荐使用框架提供的 `oltp.EnsureModels(action, models...)` 一等预热入口在服务启动阶段统一完成建库、建表和加性补列，替代手工拼接假 `Load` 查询的样板代码：

```go
// EnsureStorage 在服务接受请求和开启任何业务事务之前显式预热全部模型表。
func EnsureStorage() error {
	return oltp.EnsureModels(
		getDataAction(),
		NewSupplier(),
		NewProduct(),
		NewOrder(),
	)
}
```

对于仅传递基础 `types.IDataAction` 接口的测试桩或旧适配器，`oltp.EnsureModels` 会平滑回退到结构指针切片空 `Load` 预热；对 `oltp.Sqlite`、`oltp.MySQL`、`oltp.Postgres` 原生适配器则直接调用其 `ISchemaEnsurer.EnsureModelSchema`（并在事务内拒绝执行）。

如果需要在工程或测试阶段第一时间暴露“漏调 `EnsureStorage()`”或“未显式注入 `IDataAction`”，可启用框架内置的可选严格模式（默认关闭以保持既有项目兼容）：

- `oltp.SetStrictSchema(true)` 或在单个 `Sqlite` / `MySQL` (`Config`) / `Postgres` 实例上设置 `StrictSchema = true`：运行时读写遇到未预热表直接返回包装 `oltp.ErrSchemaNotInitialized` 的 fail-closed 错误，禁止在请求期静默建表或补列。
- `entity.SetRequireExplicitAdapter(true)`：`ModelList[T]` 缺少 `IDataAction`（`nil`）时直接返回包装 `entity.ErrExplicitAdapterRequired` 的 fail-closed 适配器，禁止静默创建进程级本地 SQLite `db/` 文件。

每个服务都必须提供 `EnsureStorage()` 启动初始化入口并接入 `IInitializeService.Initialize()`。模型较少时可直接放在根 `models.EnsureStorage()`；模型按语义拆包后使用 `models/schema` 统一枚举。事务开启后绝不能再触发 DDL，`RunInTransaction` 也不得接收或调用 `ensureStorage`。

## 模型持久化边界与双路径访问

框架支持多种数据库类型（SQLite、MySQL、PostgreSQL 等）。**SQLite 只是零配置的默认/开发选项**：本地开发与单机测试最简单，无需额外配置即可作为本地库，也可临时当作"远程"权威库；**生产与多进程共享权威库应按 MySQL 等网络库选型**，不是"只能 SQLite"。

推荐在服务**公共模型/持久化组合根**（如 `models/models.go`、`models/data_action.go`、`models/internal/store`）集中选择 `IDataAction`。对 Manage 只公开一个无参数泛型入口 `NewManageModelList[T]()`；实际连接获取方法保持私有，例如 `manageDataAction()`。后续切换库类型时**只改 models 内部实现**，Manage 与 public/private 调用点保持不变。这里共享的是无请求状态的数据访问能力；模型实例、当前用户、查询条件和响应不得放入单例。

框架自身的 Manage 控制面由 `server.json.ManageStore` 和 `run.NewWebServer()` 全部管理，不向消费方公开 `IDataAction`，也不存在 `ConfigureManageModels`。消费方业务模型仍按前述 models 组合根管理自己的数据库；不得为了复用 Core 控制面连接而把管理员模型、业务模型或 `IDataAction` 注入 `SystemManage`、Service、Provider、Hook 或 `api/manage`。

**Manage API 与 public/private 使用数据库的方式不同，不可混用：**

| 路径 | 访问方式 | 适用 |
| --- | --- | --- |
| Manage | `models.NewManageModelList[T]()` + 标准 Search/View/Add… | 管理后台；框架筛选/排序/分页；`api/manage` 不接触 DataAction |
| public/private | models 业务方法（内部 `IDataAction`）+ 可选 business | **所有**业务读写默认模式（见 01）；API 不直接 `NewModelList` |
| public/private 高吞吐写 | 04/07 专用 store：本地可靠写 + `UseWriteBehind` → 远程权威库 | 下单/支付等需水平扩展或极高 TPS 时再升级，不是简单业务的必选项 |

两者可以**共用同一 model 结构体**，通过服务公共持久化组合根的 DataAction 取连接。库类型（SQLite/MySQL 等）由 DataAction 决定，与「是否 ModelList」正交。

public/private 默认示例（01：语义方法 + `IDataAction`，不是 ModelList）：

```go
product, err := models.NewProduct().FindByID(productID) // 内部 getDataAction().Load(...)
orders, err := models.NewOrder().QueryByUser(userID)
order, err := models.NewOrder().FindOwned(orderID, userID)
err = order.Delete() // 内部 getDataAction().Delete(...)
```

集中 DataAction 示例。框架为 SQLite 提供了进程级共享入口 `entity.GetGlobalSqliteInstance(name)`；MySQL **没有**对应的 `GetGlobalMysqlInstance`，需要显式构造 `oltp.NewMySQL(&oltp.Config{...})`：

```go
var (
	dataActionOnce sync.Once
	dataAction     persistencetypes.IDataAction
)

// manageDataAction 保持在 models 内部；切换 SQLite→MySQL 只改此处实现。
func manageDataAction() persistencetypes.IDataAction {
	dataActionOnce.Do(func() {
		dataAction = entity.GetGlobalSqliteInstance(NewProduct().GetLocalDBName())
		// 生产示例（固定库）：
		// dataAction = oltp.NewMySQL(&oltp.Config{
		// 	Host: host, Port: port, User: user, Password: pass,
		// 	Database: "shop", // 固定库；动态分库时此处必须留空，见 manage.md
		// })
	})
	return dataAction
}

// NewManageModelList 是 Manage 访问 ModelList 的唯一 models 层入口。
func NewManageModelList[T persistencetypes.IModel]() *entity.ModelList[T] {
	return entity.NewModelList[T](manageDataAction())
}
```

普通动态分库不需要 `NewLocalModelList`、`NewRemoteModelList` 或按市场拆工厂：同一个 `NewManageModelList[T]()` 返回可路由 adapter，模型的 `IDBName` 与 `SearchWhere` 决定本次访问的库。只有某个模型连接的权威存储与服务默认连接真正不同，才增加语义明确的专用 ModelList 工厂；它仍不接受 `IDataAction` 参数。

## `SearchWhere` 的默认行数上限

`ModelList.SearchWhere` 在调用方未主动设置 `Size` 时会把上限设为 500 行，并在实际总数超过 500 时以 `model_search_result_capped` 记一条 `Sloww` 日志。需要更多数据时显式设置 `SearchItem.Size`，或改用分页的 `SearchAll`，不要依赖默认值扫全表。

## 数据库名与动态路由

`types.IDBName` 只有两个方法，且**都只返回 string，没有 error**：

```go
type IDBName interface {
	GetLocalDBName() string  //获取本地数据库的名称
	GetRemoteDBName() string //获取远程数据库的名称
}
```

`entity.Model` 的默认实现让两者都返回 `"models"`，因此未重写时所有模型共用同一个 `models` 库。服务公共模型基座应重写这两个方法给出本服务库名，而不是在每个具体模型上重复声明。

MySQL 解析库名的顺序是：`config.Database` 非空则固定库；否则取 `GetRemoteDBName()`，**为空时回退 `GetLocalDBName()`**；两者都空才用缓存的 `m.Name` 兜底。这个回退行为对动态分库的 fail-closed 设计影响很大，详见 [manage.md](manage.md)。

## PostgreSQL 与统一存储装配

SQLite/MySQL/PostgreSQL 统一由 models 组合根使用 `oltp.NewDataAction(types.StorageConfig{...})` 选择。Manage 与业务方法不选择驱动。PostgreSQL 必须在启动阶段、接受请求前调用 `EnsureStorage()`；只自动建库、建表、补列/索引，事务内未初始化模型直接拒绝，不自动改类型。未标注类型的 decimal 在新建列时映射 numeric；旧文本列需独立发布处理。详见 [PostgreSQL 存储指南](../../codex/POSTGRESQL_STORAGE_GUIDE.md)。

### 显式启用与升级兼容边界

- PostgreSQL 必须显式选择 `StorageConfig.Driver = "postgres"`，或显式调用 `oltp.NewPostgres`。通用工厂的空 Driver 默认 `sqlite`；原有 MySQL/SQLite 构造器仍可使用。升级 Core 不会自动切库，也不会搬迁原库数据。
- 07 示例未声明 `SHOP_ORDER_REMOTE_DRIVER` 时仍选择 MySQL 并读取 `SHOP_ORDER_REMOTE_MYSQL_*`；选择 PostgreSQL 时使用 `SHOP_ORDER_REMOTE_DRIVER=postgres` 和 `SHOP_ORDER_REMOTE_*` 配置。业务库与 Core `ManageStore` 分别配置，修改其中一个不会切换另一个。
- 07 未声明驱动时继续用原 `remoteMySQLConfig()` 和 `NewMySQL` 装配实际访问器，保留旧 DSN 支持的 `Charset`、`Loc`、连接池及 `InterpolateParams` 选择；不能把旧配置先转换为缺少这些字段的 `StorageConfig`。显式通用配置路径使用工厂自己的默认值，不是任意 MySQL DSN 参数直通。
- 未启用 PostgreSQL 不代表共享代码没有变化：查询、聚合和 MySQL 连接池身份也有调整；SQLite 周桶变化见 [统计分片](stats-and-reports.md)，控制面连接寿命变化见 [Manage 分片](manage.md)。相关测试通过不能替代所有消费方业务回归。
