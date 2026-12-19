# 协议与同步契约

## 上游接口（v3.5.0）

| 用途 | 方法与路径 | 注意 |
|---|---|---|
| 认证 | `POST /api/v1/auth/login`、`POST /api/v1/auth/refresh` | 刷新按设备会话串行，不重放不确定的进度写入 |
| 用户 | `GET /api/v1/users/me` | 校验用户 ID；下载权限不沿用登录快照 |
| 书架 | `GET /api/v1/books/page` | 分页 ID 排序；每本再次读详情验证访问及内容限制 |
| OPDS 书单 | `GET /api/v1/books/page?facet=file_type:EPUB` | 上游在分页前执行 EPUB、分类、搜索及内容限制筛选；默认按加入时间倒序 |
| 分类可见性 | `GET /api/v1/books/ids?facet=file_type:EPUB` | 导航每次读取当前可见 ID 集合，与分类缓存求交集 |
| 分类 | `GET /api/v1/libraries`、`GET /api/v1/shelves`、`GET /api/magic-shelves` | 实时校验可访问分类；魔法书架以 `facet=shelf:magic:<id>` 查询，不在桥接执行规则 |
| 详情及聚合位置 | `GET /api/v1/books/{bookId}` | 聚合位置不含来源文件 ID/版本 |
| 主 EPUB | `GET /api/v1/books/{bookId}/content` | 下载后重新确认主文件 ID；对外下载额外检查下载权限 |
| 非主 EPUB | `GET /api/v1/books/{bookId}/files/{fileId}/download` | 按已选定文件 ID 获取；适配器校验 Book→File 归属和下载权限 |
| 图片 | `GET /api/v1/media/book/{bookId}/cover`、`thumbnail` | 先检查该书权限；图片链接包含上游封面更新时间 |
| 写位置 | `POST /api/v1/books/progress` | 自行校验 Book→File 归属、版本、锚点及绑定 |

不使用 `/books/{id}/files/{fileId}/download` 获取主文件，该上游接口会拒绝主文件；也不回退到其他用户或原生 OPDS Basic 凭据。首次获取优先主 EPUB，否则选择替代格式中 ID 最小的 EPUB；随后固定使用 `revisions.file_id`，允许 PDF、其他 EPUB 或其他格式共存，但不选择补充附件。主格式切换不会改变已有选择；选定文件消失或不再是该书的 EPUB 时拒绝自动替换。主内容接口不能按 ID 取文件，因此抓取前后主文件 ID 不一致会拒绝本次获取，重试时可走选定非主文件的精确下载路径；一次请求内主文件来回切换、最终恢复相同 ID 的竞态仍无法识别。

参考源码：[BookController](../ref/grimmory/backend/src/main/java/org/booklore/controller/BookController.java)、[ReadingProgressService](../ref/grimmory/backend/src/main/java/org/booklore/service/progress/ReadingProgressService.java)、[BookLoreUser](../ref/grimmory/backend/src/main/java/org/booklore/model/dto/BookLoreUser.java)。`ref/` 为本地研究输入，不放入生产镜像。

## 客户端接口

Reader 返回 `{isSuccess,errorMsg,data}`。实际测试确认小幻的核心调用为：

| 方法 | `/reader3/` 下的路径 | 输入 |
|---|---|---|
| POST | `login` | JSON `username/password`，用于配置登录 |
| GET | `getUserInfo` | 设备令牌 |
| POST | `logout` | 设备令牌 |
| GET | `getBookshelf` | 设备令牌；只列已获取、版本有效的 EPUB |
| GET | `getShelfBook` | `url` |
| GET / POST | `getBookInfo`、`getChapterList` | 查询 `url` 或 JSON `url`/`book.bookUrl`/`searchBook.bookUrl` |
| POST | `saveBookProgress` | JSON `url,index`，index 为必需的整数 |
| GET / POST | `getBookContent` | 返回 `USE_OPDS_EPUB_IMPORT` |

令牌使用查询 `accessToken`；也支持配置页 Cookie、Bearer 和 OPDS Basic 密码。多种凭据冲突会拒绝。书籍 URL 为同步标识，不是可直接下载或任意访问的服务器地址。`v` 不作为读写时间。未实现的修改书库接口返回错误。

### OPDS 目录

| GET 路径 | 内容 |
|---|---|
| `/opds` | navigation feed，八个入口：全部、最近添加、书库、书架、魔法书架、作者、系列、随机推荐 |
| `/opds/catalog`、`/opds/recent` | acquisition feed，默认按加入时间倒序 |
| `/opds/surprise` | 随机最多 25 本，不分页 |
| `/opds/libraries`、`/opds/shelves`、`/opds/magic-shelves` | 非空分类；普通书架为自己的，魔法书架为自己的及公开的 |
| `/opds/authors`、`/opds/series` | 完整分页的作者、系列目录，名称稳定排序，不使用有 100 项上限的上游 facets |
| `/opds/search.opds` | OpenSearch 描述，模板为 `/opds/catalog?q={searchTerms}` |
| `/opds?page=N` | 兼容旧平铺书单入口 |

页码 `page` 从 0 开始，`size` 默认 50、允许 1–100。提供 first、last、previous、next 和 OpenSearch 结果数。书单支持 `q` 搜索，并最多附加一种分类参数：`libraryId`、`shelfId`、`magicShelfId`、`author`、`series`；翻页保留筛选。上游分页前限定正式 EPUB，主文件和替代格式都可匹配，补充附件不匹配。详情访问检查期间书籍被删除、撤权或失去 EPUB 时跳过该条，分页数量以本次上游查询为准。

每本书只提供现有 `/books/{id}/epub` 下载链接。目录不下载或解析 EPUB、不建立文件绑定，也不根据暂停状态隐藏书籍；固定文件消失而仍有其他 EPUB 时仍展示书籍，下载继续拒绝自动换文件。书籍条目 ID 和 Reader 标识保持稳定。元数据包括独立作者、简介、出版社、语言、分类、ISBN10、系列及序号；有封面更新时间时提供封面和缩略图及版本参数。所有链接基于 `PUBLIC_BASE_URL`。

分类投影通过分页读取 EPUB 元数据构建，按用户缓存 30 秒、总容量限制 64 MiB，同用户并发刷新合并。只缓存分类所需字段，不缓存令牌、进度和下载授权；每次导航用实时可见 EPUB ID 集合剔除失去访问资格的书，分类资格实时检查。新书、分类关系和元数据更改最多延迟 30 秒。读取失败不返回部分分类或伪造空目录。

OPDS 使用现有设备令牌和 JWT REST，不要求原生 OPDS 开关、Basic 账号或 `canAccessOpds` 权限；下载要求 `canDownload` 或管理员权限。`/books/{id}/epub` 基于派生文件生成 ETag、长度和 Range，支持 200/206/416 与条件请求；每次都先重新鉴权。`/books/{id}/cover`、`/books/{id}/thumbnail` 同样重新鉴权。

## 位置转换

EPUB 3 nav 或 EPUB 2 NCX 按导航顺序扁平化，无导航按 spine。要求导航位置可解析、唯一且按阅读顺序递增；不猜测外部链接、无效锚点或非单调导航。支持 UTF-8、带 BOM 或 XML 签名的 UTF-16。资源直接保留；只在 OPF 增加 `legado:*` 元数据，在章节起点加入兼容注释，不增加可见 DOM 元素。该规则改变时必须更新映射版本。

恢复顺序为 **CFI → href → 百分比 → 开头**。字段缺失时才降级；存在但无效的所选位置返回明确错误，不改用低优先级字段或章节零。CFI 有效时忽略附带的 href、全书百分比和章节内百分比；href 有效时忽略全书百分比。没有任何 EPUB 位置时保留“无云端进度”，不向上游写入零进度，也不制造新的云端更新时间。

CFI 支持可验证的 package/spine 路径、元素与文本步、UTF-16 字符偏移和同文档正向范围。Foliate 双页视口可能横跨目录章节：仅当精确 href 锚点位于该有效范围内时，用它消歧恢复章节；写回清除该跨章 CFI。无法解析的 CFI（含不支持的空间/时间定位）、无锚点可消歧的跨章范围、无法唯一归属的 fragment+章节内百分比仍返回错误。只有低优先级字段冲突不再阻止有效位置。

写回仍是目录章节级：跳章使用目标章节 href 和估算百分比，并清除旧 CFI；同章保留可验证的精细 CFI，但百分比根据当前 EPUB 的实际位置估算，不复制可能由其他格式更新的聚合百分比。估算以 spine 文档大小和 DOM 区域为权重，不等同真实阅读字数百分比，也不据此主动标记读完。

## 状态与来源

```mermaid
stateDiagram-v2
  [*] --> new: 已选定 EPUB 且无云端位置
  [*] --> bound: 读取并接纳有效聚合位置
  [*] --> paused: 所选位置无效或文件不匹配
  new --> bound: 读取时发现并接纳有效历史位置
  new --> pending: 校验后提交首次保存
  bound --> pending: 校验后保存
  pending --> bound: 上游成功且读回一致
  pending --> paused: 超时、失败或读回不确定
  bound --> bound: 同版本有效位置，允许相同或缺失时间
  bound --> new: 成功读取确认 EPUB 位置已清空
  bound --> paused: 位置无效、版本变化或写入不确定
  paused --> bound: 位置或旧策略暂停重新验证成功
  paused --> new: 旧策略重新检查确认无云端位置
```

`new` 返回书籍元数据但省略全部云端进度字段，不用 0 占位；显式的百分比零仍是有效云端位置。已绑定位置被清空时也返回无云端位置，保留本地成功保存的审计时间，等客户端实际保存后才写入新的位置。`paused` 返回明确错误；503、鉴权失败和解析失败不会变成章节零，也不授权保存端略过检查。没有后台重试、排队覆盖或跨版本迁移。

文件 ID 与内容版本一致时，位置解析错误以及旧版格式、来源、重置、时间策略导致的暂停会重新校验；位置仍无效时继续报错。旧版 `HISTORICAL_PROGRESS_UNBOUND` 仅在没有位置摘要、位置时间和成功保存记录时重新检查。版本变化、未完成写入、写入或读回结果不确定的暂停保持不变。

桥接未绑定时，下载或 Reader 读取请求会按恢复优先级采用已有 EPUB 位置，直接建立 `bound`；此过程只写本地绑定，不向 Grimmory 提交进度。无位置时返回 `new`，所选位置无效时保留原记录并报错。如果先收到保存请求发现尚未接纳的位置，返回 HTTP 409、`UPSTREAM_PROGRESS_AVAILABLE`，等读取请求建立绑定后再允许保存。

绑定粒度仍为用户、Book ID、选定 File ID、源 SHA-256 与映射版本，每本书只选择一个同步 EPUB。恢复使用 Grimmory 原生的书级 `epubProgress`，不要求聚合 DTO 提供不存在的来源证明；PDF 等格式可以影响百分比和时间，其他 EPUB、MOBI 等甚至共用这一位置字段。不能承诺逐文件独立进度，已有绑定的版本不匹配时仍拒绝自动迁移。首次保存前重读上游；首次写入读回比较实际采用的位置，附带共享百分比变化不作为冲突。这些检查不能形成跨服务原子性保证。

`durChapterTime` 使用首次观察到该有效位置时的上游书级 `lastReadTime`，不声称它是选定文件的独立阅读时间。相同有效位置仅附带百分比或聚合时间变化时，不更新已公布的位置时间。位置变化可以使用相同、较早或缺失的时间；时间缺失或非正数时省略 `durChapterTime`，不取服务器当前时间代替。适配器选择最后到达的有效写入，允许回退；不能区分小幻主动跳章与打开自动保存，也不能阻止所有过期设备覆盖。

v3.5.0 的进度读回只有秒级时间，同秒位置变化不再使桥接永久暂停。小幻自身是否采用某条云端位置仍受其时间比较、冲突提示和本地状态影响，不通过伪造更晚时间强制覆盖。

## 错误排查

| 代码 | 行为与处理 |
|---|---|
| `HISTORICAL_PROGRESS_UNBOUND` | 旧版历史暂停；刷新 Reader 源或重新获取 EPUB，符合恢复条件时自动接纳 |
| `UPSTREAM_PROGRESS_AVAILABLE` | 首次保存发现尚未接纳的历史进度；本次不写入，先通过下载或 Reader 读取建立绑定 |
| `UNSUPPORTED_BOOK_FILES` / `BOOK_FILES_CHANGED` | 没有可阅读 EPUB、原选定 EPUB 不可用，或主内容抓取期间主文件变化；不自动换用其他 EPUB |
| `EPUB_VERSION_MISMATCH` / `EPUB_VERSION_CHANGED` | 本地版本过期，旧 URL 拒写；新版本历史进度仍需明确归属 |
| `UPSTREAM_PROGRESS_RESET` | 旧版重置暂停；新规则重新读取后返回无云端位置，不自动写零 |
| `PROGRESS_TIME_UNKNOWN` / `PROGRESS_TIME_AMBIGUOUS` | 旧版时间暂停；同版本可重新校验，缺失时间不伪造 |
| `INVALID_PROGRESS_CFI` / `INVALID_PROGRESS_HREF` / `INVALID_PROGRESS_PERCENT` | 所选最高优先级位置无效，保留上游记录并返回错误 |
| `CONFLICTING_PROGRESS_POSITION` | 旧版字段冲突暂停；新规则按最高优先级有效位置重新检查 |
| `UPSTREAM_WRITE_UNCONFIRMED` / `WRITE_READBACK_FAILED` | 写入结果可能已生效，禁止后台重试 |
| `DOWNLOAD_PERMISSION_REQUIRED` | 当前用户缺少下载权限；不因缓存命中绕过 |
| `CACHE_BUSY` | 当前缓存条目均在使用或达到容量限制，稍后重试 |
| `INVALID_OPDS_QUERY` / `INVALID_PAGE` | 分类参数冲突、无效页码/大小或未知参数；修正请求后重试 |

配置页的状态是最后一次验证或保存结果，不是持续后台探测。`lastSuccess` 为适配器最后一次保存并读回成功的时间，不伪装成上游阅读时间。
