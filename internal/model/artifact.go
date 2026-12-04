package model

// ============ 可发布制品目录（主库 artifacts 表，迁移 0016） ============
//
// 🔴 与 tool_packages（本机已安装状态）的**本质区别（改动前必读，勿合并两表）**：
//   - tool_packages：一包一行，只存当前启用版本 + previous_version 回滚指针；
//   - Artifact（本结构）：粒度 (kind, name, version)，**多版本并存**，
//     因为客户端可能停在旧版，服务端必须能下发历史版本。
//
// 数据流向是**单向派生**：包产物（internal/market 的 pkg.zip）→ 登记到 artifacts。
// 禁止反向：本结构不参与「本机装了什么」的判定（那是 tool_packages 与设备
// capabilities 投影的职责）。
//
// 字段与 0016_artifacts.sql 的列一一对应（JSON 标签 snake_case，与 model.Workspace 同风格）。

// ArtifactOrigin 制品来源（origin 列）。
type ArtifactOrigin string

const (
	// ArtifactOriginBuiltin 编译期内置（随服务端二进制分发）。
	ArtifactOriginBuiltin ArtifactOrigin = "builtin"
	// ArtifactOriginMarket 市场包（pkg.zip，需签名校验）。
	ArtifactOriginMarket ArtifactOrigin = "market"
	// ArtifactOriginExtension 拓展生成（拓展治理面产出）。
	ArtifactOriginExtension ArtifactOrigin = "extension"
)

// Artifact 可发布制品目录项（artifacts 表一行）。
//
// Kind 取值对齐 toolapi.Kind 的词汇表（builtin / mcp / http / package / wasm）
// 并额外允许 skill；此处用 string 而非 toolapi.Kind，避免 model 反向依赖 pkg。
type Artifact struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Risk    Risk   `json:"risk"`
	// InstallMode 安装方式（"随包内置" / "按需下发"，文档 §2.3）。
	InstallMode string `json:"install_mode"`
	// Deps 客户端依赖标签（对应 deps_json 列，**读写时由仓储层做 JSON 编解码**）。
	// 例：["fs", "shell", "node>=18"]。它不是包依赖（不表达「A 依赖 B 包」）。
	Deps []string `json:"deps,omitempty"`
	// Entrypoint 包内可执行文件相对路径。
	Entrypoint string `json:"entrypoint,omitempty"`
	// ContentHash sha256（幂等键的一半，文档 §2.5）。
	ContentHash string `json:"content_hash,omitempty"`
	// Signature ed25519 签名；缺失时端侧默认拒绝安装（文档 §2.6）。
	Signature string `json:"signature,omitempty"`
	// Origin 来源（builtin | market | extension）。
	Origin ArtifactOrigin `json:"origin"`
	// MinHostVersion 最低宿主（客户端）版本；不满足则安装置 blocked。
	MinHostVersion string `json:"min_host_version,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
}
