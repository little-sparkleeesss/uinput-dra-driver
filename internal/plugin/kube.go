package plugin

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubeClient is the narrow Kubernetes API surface used by the plugin. It is
// intentionally small so unit tests can provide a simple fake without pulling
// in a full clientset fake.
type KubeClient interface {
	GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
	GetResourceClaim(ctx context.Context, namespace, name string) (*resourceapi.ResourceClaim, error)
	CreateEvent(ctx context.Context, namespace string, event *corev1.Event) (*corev1.Event, error)
}

type clientsetKubeClient struct {
	client kubernetes.Interface
}

// NewKubeClient wraps a client-go clientset.
func NewKubeClient(client kubernetes.Interface) KubeClient {
	return &clientsetKubeClient{client: client}
}

func (c *clientsetKubeClient) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("未配置 Kubernetes client")
	}
	return c.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *clientsetKubeClient) GetResourceClaim(ctx context.Context, namespace, name string) (*resourceapi.ResourceClaim, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("未配置 Kubernetes client")
	}
	return c.client.ResourceV1().ResourceClaims(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (c *clientsetKubeClient) CreateEvent(ctx context.Context, namespace string, event *corev1.Event) (*corev1.Event, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("未配置 Kubernetes client")
	}
	return c.client.CoreV1().Events(namespace).Create(ctx, event, metav1.CreateOptions{})
}
