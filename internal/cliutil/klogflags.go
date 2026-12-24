// Package cliutil 存放命令行入口共用的小工具。
package cliutil

import "flag"

// LocalizeKlogFlags 将 klog 注册到 flag.CommandLine 的标准日志参数说明就地替换为中文。
// 需在 klog.InitFlags(nil) 之后调用。
func LocalizeKlogFlags() {
	texts := map[string]string{
		"add_dir_header":                   "若为 true，在日志消息头部加入源文件目录",
		"alsologtostderr":                  "同时输出日志到 stderr 和文件（-logtostderr=true 时无效）",
		"alsologtostderrthreshold":         "当 -alsologtostderr=true 时，记录达到或高于该级别的日志到 stderr（-logtostderr=true 时无效）",
		"legacy_stderr_threshold_behavior": "若为 true，-logtostderr=true 时忽略 stderrthreshold（旧行为）；若为 false，即使 -logtostderr=true 也会遵守 stderrthreshold",
		"log_backtrace_at":                 "当日志输出到 file:N 行时，打印调用栈",
		"log_dir":                          "非空时，将日志文件写入该目录（-logtostderr=true 时无效）",
		"log_file":                         "非空时，使用该日志文件（-logtostderr=true 时无效）",
		"log_file_max_size":                "日志文件最大大小（-logtostderr=true 时无效），单位 MB；0 表示不限制",
		"logtostderr":                      "将日志输出到 stderr 而不是文件",
		"one_output":                       "若为 true，只写入对应严重级别的日志（不再同时写入更低级别；-logtostderr=true 时无效）",
		"skip_headers":                     "若为 true，不在日志消息中添加头部前缀",
		"skip_log_headers":                 "若为 true，打开日志文件时不写头部（-logtostderr=true 时无效）",
		"stderrthreshold":                  "写入文件和 stderr 时，达到或高于该级别的日志输出到 stderr（-logtostderr=true 或 -alsologtostderr=true 时无效，除非 -legacy_stderr_threshold_behavior=false）",
		"v":                                "日志详细级别数值",
		"vmodule":                          "按文件过滤日志的 pattern=N 列表，以逗号分隔",
	}
	for name, usage := range texts {
		if f := flag.Lookup(name); f != nil {
			f.Usage = usage
		}
	}
}
