package netproxy

import "crypto/tls"

// tls12 最低 TLS 版本常量（Go 默认即为 TLS 1.2，显式声明便于审计与统一）。
const tls12 uint16 = tls.VersionTLS12

// tlsConfig 构造最小 TLS 配置：只约束最低版本，不干预证书校验逻辑。
//
// 刻意不提供 InsecureSkipVerify 开关：代理场景下跳过证书校验等于把
// 中间人风险合法化，宁可让连接失败。
func tlsConfig(minVersion uint16) *tls.Config {
	return &tls.Config{MinVersion: minVersion}
}
