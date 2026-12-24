// Command uinput-dra-plugin is the Kubernetes DRA node plugin for the
// uinput-dra input device driver.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"uinput-dra-driver/internal/agentapi"
	"uinput-dra-driver/internal/cdi"
	"uinput-dra-driver/internal/cliutil"
	"uinput-dra-driver/internal/plugin"
	"uinput-dra-driver/internal/version"
)

func main() {
	if err := run(); err != nil {
		klog.ErrorS(err, "uinput DRA 节点插件异常退出")
		klog.Flush()
		os.Exit(1)
	}
	klog.Flush()
}

func run() error {
	klog.InitFlags(nil)
	cliutil.LocalizeKlogFlags()

	var (
		driverName             = flag.String("driver-name", cdi.DriverName, "DRA 驱动名")
		nodeName               = flag.String("node-name", os.Getenv("NODE_NAME"), "节点名（默认取 NODE_NAME 环境变量）")
		nodeUID                = flag.String("node-uid", os.Getenv("NODE_UID"), "节点 UID（可选，默认取 NODE_UID 环境变量）")
		stateDir               = flag.String("state-dir", agentapi.DefaultStateDir, "共享宿主状态目录")
		agentSocket            = flag.String("agent-socket", agentapi.DefaultSocketPath, "agent 控制 socket 路径")
		cdiDir                 = flag.String("cdi-dir", plugin.DefaultCDIDir, "CDI spec 目录")
		pluginDir              = flag.String("plugin-dir", plugin.DefaultPluginDir, "kubelet 插件数据目录")
		registrarDir           = flag.String("registrar-dir", plugin.DefaultRegistrarDir, "kubelet 插件注册目录")
		hostDevDir             = flag.String("host-dev-dir", plugin.DefaultHostDevDir, "宿主 /dev 目录")
		hostGroupFile          = flag.String("host-group-file", plugin.DefaultHostGroupFile, "宿主 group 文件")
		hostUdevDir            = flag.String("host-udev-dir", plugin.DefaultHostUdevDir, "宿主 udev 数据库目录")
		inputGroupName         = flag.String("input-group-name", plugin.DefaultInputGroupName, "宿主 input 组名")
		capacity               = flag.Int64("capacity", plugin.DefaultCapacity, "本节点公布的并发输入会话容量")
		poolName               = flag.String("pool-name", "", "ResourceSlice 池名（默认使用节点名）")
		deviceName             = flag.String("device-name", plugin.DefaultDeviceName, "组合输入设备名")
		capacityName           = flag.String("capacity-name", plugin.DefaultCapacityName, "不带驱动域名前缀的容量名")
		capacityDefaultRequest = flag.Bool("capacity-default-request", true, "发布默认容量请求策略 1")
		kubeconfig             = flag.String("kubeconfig", "", "kubeconfig 路径（为空时使用集群内配置）")
		bootIDFile             = flag.String("boot-id-file", plugin.DefaultBootIDPath, "内核 boot ID 文件")
		publishInterval        = flag.Duration("publish-interval", plugin.DefaultPublishInterval, "ResourceSlice 就绪状态评估间隔")
		reconcileInterval      = flag.Duration("reconcile-interval", plugin.DefaultReconcileInterval, "后台调谐间隔")
		agentTimeout           = flag.Duration("agent-timeout", plugin.DefaultAgentTimeout, "agent 控制请求超时")
	)
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "用法：%s [选项]\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if *nodeName == "" {
		return errors.New("必须提供 --node-name（或设置 NODE_NAME 环境变量）")
	}
	if *capacity <= 0 {
		return fmt.Errorf("--capacity 必须为正数，实际为 %d", *capacity)
	}
	if *driverName == "" {
		return errors.New("--driver-name 不能为空")
	}

	restConfig, err := buildRestConfig(*kubeconfig)
	if err != nil {
		return err
	}
	restConfig.QPS = 20
	restConfig.Burst = 40
	if restConfig.UserAgent == "" {
		restConfig.UserAgent = "uinput-dra-plugin/" + version.Version
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("创建 Kubernetes clientset 失败：%w", err)
	}

	if err := os.MkdirAll(*pluginDir, 0o755); err != nil {
		return fmt.Errorf("创建 kubelet 插件目录 %s 失败：%w", *pluginDir, err)
	}
	if err := os.MkdirAll(*registrarDir, 0o755); err != nil {
		return fmt.Errorf("创建 kubelet 注册目录 %s 失败：%w", *registrarDir, err)
	}

	agentClient := agentapi.NewClient(*agentSocket)
	plug, err := plugin.New(plugin.Config{
		DriverName:             *driverName,
		NodeName:               *nodeName,
		NodeUID:                *nodeUID,
		StateDir:               *stateDir,
		CDIDir:                 *cdiDir,
		Host:                   plugin.HostConfig{DevDir: *hostDevDir, GroupFile: *hostGroupFile, UdevDir: *hostUdevDir, InputGroupName: *inputGroupName},
		PoolName:               *poolName,
		DeviceName:             *deviceName,
		CapacityName:           *capacityName,
		Capacity:               *capacity,
		CapacityDefaultRequest: *capacityDefaultRequest,
		KubeClient:             plugin.NewKubeClient(clientset),
		Agent:                  agentClient,
		AgentSocket:            *agentSocket,
		BootIDPath:             *bootIDFile,
		ReconcileInterval:      *reconcileInterval,
		PublishInterval:        *publishInterval,
		AgentTimeout:           *agentTimeout,
	})
	if err != nil {
		return fmt.Errorf("初始化插件失败：%w", err)
	}

	signalCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	opts := []kubeletplugin.Option{
		kubeletplugin.DriverName(*driverName),
		kubeletplugin.KubeClient(clientset),
		kubeletplugin.NodeName(*nodeName),
		kubeletplugin.PluginDataDirectoryPath(*pluginDir),
		kubeletplugin.RegistrarDirectoryPath(*registrarDir),
		kubeletplugin.CDIDirectory(*cdiDir),
		kubeletplugin.HealthService(false),
	}
	if *nodeUID != "" {
		opts = append(opts, kubeletplugin.NodeUID(types.UID(*nodeUID)))
	}

	// Keep the kubeletplugin helper lifecycle independent from the signal
	// context so shutdown can stop the plugin loops before the gRPC servers.
	helperCtx := klog.NewContext(context.Background(),
		klog.LoggerWithValues(klog.Background(), "node", *nodeName, "driver", *driverName))
	helper, err := kubeletplugin.Start(helperCtx, plug, opts...)
	if err != nil {
		return fmt.Errorf("启动 kubelet DRA 插件失败：%w", err)
	}
	plug.AttachHelper(helper)
	plug.SetKubeletConnected(func() bool {
		status := helper.RegistrationStatus()
		return status != nil && status.PluginRegistered
	})

	if err := plug.Start(signalCtx); err != nil {
		helper.Stop()
		return fmt.Errorf("启动插件后台循环失败：%w", err)
	}
	klog.InfoS("uinput DRA 节点插件已启动", "node", *nodeName, "driver", *driverName, "capacity", *capacity, "cdiDir", *cdiDir)

	<-signalCtx.Done()
	klog.InfoS("uinput DRA 节点插件正在关闭", "node", *nodeName)
	plug.Stop()
	helper.Stop()
	return nil
}

func buildRestConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("加载 kubeconfig %s 失败：%w", kubeconfig, err)
		}
		return cfg, nil
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("加载集群内 Kubernetes 配置失败：%w", err)
	}
	return cfg, nil
}
