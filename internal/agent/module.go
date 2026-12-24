package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"uinput-dra-driver/internal/agentapi"
)

// readModuleParams reads the optional kernel module status parameters.
func readModuleParams(cfg Config) (loaded bool, version, ready, reason, stats string) {
	modDir := filepath.Join(cfg.SysfsRoot, "module", cfg.ModuleName)
	if _, err := os.Stat(modDir); err != nil {
		return false, "", "", "", ""
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(modDir, "parameters", name))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	return true, read("version"), read("ready"), read("reason"), read("stats")
}

// detectHandlerIsolation reports the optional kernel module ("full" mode)
// status and baseline residual risk information. Kept as a wrapper for unit
// tests; production callers use detectHandlerIsolationWithExisting.
func detectHandlerIsolation(cfg Config, vtSessions []string, consoleActive string) agentapi.HandlerIsolationStatus {
	return detectHandlerIsolationWithExisting(cfg, vtSessions, consoleActive, 0, true)
}

// detectHandlerIsolationWithExisting applies the full-mode readiness rule:
// the module must be loaded and ready, the ownership table must be available,
// and no pre-existing non-host input devices may remain (runtime upgrade rule:
// old Pod devices attached before the module are not hot-detached; full mode
// waits until they unregister).
func detectHandlerIsolationWithExisting(cfg Config, vtSessions []string, consoleActive string, nonHostInputs int, inputsKnown bool) agentapi.HandlerIsolationStatus {
	requested := cfg.HandlerIsolation
	if requested == "" {
		requested = "auto"
	}
	st := agentapi.HandlerIsolationStatus{
		Requested:        requested,
		Active:           "baseline",
		ActiveVTSessions: vtSessions,
	}

	loaded, version, readyStr, modReason, modStats := readModuleParams(cfg)
	st.ModuleLoaded = loaded
	st.ModuleVersion = version
	st.ModuleReady = loaded && readyStr == "Y"
	st.ModuleReason = modReason
	st.ModuleStats = modStats
	modReady := st.ModuleReady

	riskParts := []string{
		"baseline 模式：Pod 创建的虚拟键盘可到达宿主 VT/sysrq handler（导致重启/DoS）；legacy 聚合节点（mice/mouseN/jsN）仍可被宿主写入",
	}
	if len(vtSessions) > 0 {
		riskParts = append(riskParts, fmt.Sprintf("检测到活动 VT 会话（%d 个）：可能向宿主 login/getty 注入按键", len(vtSessions)))
	} else {
		riskParts = append(riskParts, "当前未检测到活动 VT 会话；之后启动的 getty/login 仍会暴露")
	}
	if consoleActive != "" {
		riskParts = append(riskParts, "console 活动："+consoleActive)
	}
	risk := strings.Join(riskParts, "；")

	fullReadyReason := func() (bool, string, int) {
		if !modReady {
			return false, "", 0
		}
		if !inputsKnown {
			return false, "内核模块已就绪，但 BPF 归属表不可用", 0
		}
		if nonHostInputs > 0 {
			return false, fmt.Sprintf("内核模块已就绪，但需要等待 %d 个已存在的非宿主输入设备注销后才能进入 full 模式", nonHostInputs), nonHostInputs
		}
		return true, "内核 handler-isolation 模块已加载并就绪", 0
	}

	switch requested {
	case "disabled":
		st.Reason = "handlerIsolation 已被配置禁用"
		st.Active = "baseline"
	case "enabled":
		if !modReady {
			st.Active = "unhealthy"
			if !st.ModuleLoaded {
				st.Reason = "handlerIsolation=enabled，但内核模块 " + cfg.ModuleName + " 未加载"
			} else {
				st.Reason = "handlerIsolation=enabled，但内核模块 " + cfg.ModuleName + " 未就绪"
				if st.ModuleReason != "" {
					st.Reason += "：" + st.ModuleReason
				}
			}
		} else if ok, reason, waiting := fullReadyReason(); !ok {
			st.Active = "unhealthy"
			st.Reason = "handlerIsolation=enabled，但 full 模式未就绪：" + reason
			st.WaitingForExistingPodDevices = waiting
		} else {
			st.Active = "full"
			st.Reason = reason
		}
	case "auto":
		if ok, reason, _ := fullReadyReason(); ok {
			st.Active = "full"
			st.Reason = reason
		} else {
			st.Active = "baseline"
			if !st.ModuleLoaded {
				st.Reason = "可选内核模块 " + cfg.ModuleName + " 未加载/不可用；以 baseline 模式运行（接受残余风险）"
			} else if !st.ModuleReady {
				st.Reason = "可选内核模块 " + cfg.ModuleName + " 已加载但未就绪"
				if st.ModuleReason != "" {
					st.Reason += "：" + st.ModuleReason
				}
				st.Reason += "；以 baseline 模式运行（接受残余风险）"
			} else if !inputsKnown {
				st.Reason = "可选内核模块已就绪，但归属表不可用；以 baseline 模式运行（接受残余风险）"
			} else {
				st.Reason = fmt.Sprintf("内核模块已就绪，但正在等待 %d 个已存在的非宿主输入设备注销；在此之前以 baseline 模式运行", nonHostInputs)
				st.WaitingForExistingPodDevices = nonHostInputs
			}
		}
	default:
		st.Active = "unhealthy"
		st.Reason = fmt.Sprintf("无效的 handlerIsolation 模式 %q（应为 auto|enabled|disabled）", requested)
	}
	if st.Active != "full" {
		st.Risk = risk
	}
	return st
}
