#!/usr/bin/env bash
# 重新生成制品签名黄金 fixture（供 hd-runner 的跨端验签门禁使用）。
#
# 用法：
#   ./scripts/gen-artifact-fixture.sh
#
# 何时必须运行：
#   - 改动 internal/market/format.go 的 BuildDigests / Sign / 摘要格式；
#   - 改动 internal/market/pack.go 的包结构（pkg.zip 里放哪些文件）；
#   - 改动 crates/hd-runner/src/installer/verify.rs 的验签载荷语义。
#
# 🔴 CI 会把「生成后 git diff 非空」判为失败 —— 说明签名语义变了但 fixture
#    没重新生成并提交，下游 Rust 侧就会静默漂移。
#
# 为什么需要这道门禁：服务端与端侧的单测**各自都能全绿**却互不一致
# （详见 R1 缺陷）。唯一可靠的判据是「用当前服务端实现重新生成，再比字节」。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="$ROOT/../harness_desktop/crates/hd-runner/tests/fixtures/artifact"

if [[ ! -d "$(dirname "$(dirname "$(dirname "$OUT")")")" ]]; then
  echo "❌ 未找到目标仓库，请确认 harness_desktop 与本仓同级：$OUT" >&2
  exit 1
fi

cd "$ROOT"
go run scripts/gen-artifact-fixture.go -out "$OUT"
echo "✅ 已同步到 $OUT"
