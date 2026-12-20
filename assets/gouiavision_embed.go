package assets

import _ "embed"

// GouiaVisionJar 是手机端常驻识图 DEX-JAR；构建 Gua 前由 GouiaVision 项目生成并复制到本目录。
//go:embed GouiaVision.jar
var GouiaVisionJar []byte
