// Package assets 嵌入 UIAutomator2 运行所需的资源文件。
//
// 通过 go:embed 将 u2.jar 编译到 Go 二进制中，
// 使用者无需手动管理资源文件路径。
package assets

import "embed"

// JarData 是 UIAutomator2 服务 JAR 文件。
//
//go:embed u2.jar
var JarData []byte

// FS 提供对嵌入 JAR 文件的文件系统访问。
//
//go:embed *.jar
var FS embed.FS
