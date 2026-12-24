package plugin

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// EventReasonPrepareFailed is the Event reason emitted on ResourceClaim Prepare failures.
	EventReasonPrepareFailed = "UinputPrepareFailed"
	// EventReasonResourcesUnavailable is emitted on Node when resources are withdrawn due to prerequisites.
	EventReasonResourcesUnavailable = "UinputResourcesUnavailable"
	// EventReasonResourcesWithdrawn is emitted on Node when a fatal publish error withdraws resources.
	EventReasonResourcesWithdrawn = "UinputResourcesWithdrawn"

	eventComponent     = "uinput-dra-plugin"
	maxEventMessageLen = 1024
	eventTimeout       = 5 * time.Second
)

func (p *Plugin) reportPrepareFailure(ctx context.Context, claim *resourceapi.ResourceClaim, cause error) {
	if claim == nil {
		p.log(ctx).Error(cause, "ResourceClaim Prepare 失败（nil claim）", "reason", cause.Error())
		return
	}
	podUIDs := reservedPodUIDs(claim)
	logger := p.logForClaim(ctx, claim)
	logger.Error(cause, "ResourceClaim Prepare 失败", "podUIDs", podUIDs, "reason", cause.Error())
	p.emitPrepareFailureEvent(ctx, claim, podUIDs, cause)
}

func (p *Plugin) emitPrepareFailureEvent(ctx context.Context, claim *resourceapi.ResourceClaim, podUIDs []string, cause error) {
	if p.cfg.KubeClient == nil || claim == nil || claim.Namespace == "" {
		return
	}
	now := time.Now()
	message := prepareFailureMessage(p.cfg.NodeName, claim, podUIDs, cause)
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      prepareEventName(claim, now),
			Namespace: claim.Namespace,
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: "resource.k8s.io/v1",
			Kind:       "ResourceClaim",
			Namespace:  claim.Namespace,
			Name:       claim.Name,
			UID:        claim.UID,
		},
		Reason:              EventReasonPrepareFailed,
		Message:             message,
		Source:              corev1.EventSource{Component: eventComponent},
		FirstTimestamp:      metav1.NewTime(now),
		LastTimestamp:       metav1.NewTime(now),
		Count:               1,
		Type:                corev1.EventTypeWarning,
		EventTime:           metav1.NewMicroTime(now),
		Action:              "Prepare",
		ReportingController: eventComponent,
		ReportingInstance:   p.cfg.NodeName,
	}
	ectx, cancel := eventContext(ctx)
	defer cancel()
	if _, err := p.cfg.KubeClient.CreateEvent(ectx, claim.Namespace, ev); err != nil {
		p.logForClaim(ctx, claim).Error(err, "创建 Prepare 失败 Event 失败", "eventName", ev.Name)
	}
}

func (p *Plugin) emitNodeEvent(ctx context.Context, reason, message string) {
	if p.cfg.KubeClient == nil || p.cfg.NodeName == "" {
		return
	}
	now := time.Now()
	reasonPart := sanitizeNameComponent(reason)
	if len(reasonPart) > 32 {
		reasonPart = reasonPart[:32]
	}
	nodePart := sanitizeNameComponent(p.cfg.NodeName)
	if len(nodePart) > 32 {
		nodePart = nodePart[:32]
	}
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("uinput-%s-%s-%x", reasonPart, nodePart, now.UnixNano()),
			Namespace: "default",
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: "v1",
			Kind:       "Node",
			Name:       p.cfg.NodeName,
			UID:        types.UID(p.cfg.NodeUID),
		},
		Reason:              reason,
		Message:             truncateMessage(fmt.Sprintf("node=%s %s", p.cfg.NodeName, message), maxEventMessageLen),
		Source:              corev1.EventSource{Component: eventComponent},
		FirstTimestamp:      metav1.NewTime(now),
		LastTimestamp:       metav1.NewTime(now),
		Count:               1,
		Type:                corev1.EventTypeWarning,
		EventTime:           metav1.NewMicroTime(now),
		Action:              "Publish",
		ReportingController: eventComponent,
		ReportingInstance:   p.cfg.NodeName,
	}
	ectx, cancel := eventContext(ctx)
	defer cancel()
	if _, err := p.cfg.KubeClient.CreateEvent(ectx, "default", ev); err != nil {
		p.log(ctx).Error(err, "创建 Node Event 失败", "reason", reason)
	}
}

func prepareFailureMessage(node string, claim *resourceapi.ResourceClaim, podUIDs []string, cause error) string {
	pods := "无"
	if len(podUIDs) > 0 {
		pods = strings.Join(podUIDs, ",")
	}
	msg := fmt.Sprintf("node=%s claim=%s/%s claimUID=%s podUIDs=%s reason=%s", node, claim.Namespace, claim.Name, claim.UID, pods, cause)
	return truncateMessage(msg, maxEventMessageLen)
}

func prepareEventName(claim *resourceapi.ResourceClaim, now time.Time) string {
	uid := sanitizeNameComponent(string(claim.UID))
	if len(uid) > 16 {
		uid = uid[:16]
	}
	if uid == "" {
		uid = "claim"
	}
	return fmt.Sprintf("uinput-prepare-failed-%s-%x", uid, now.UnixNano())
}

func sanitizeNameComponent(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if valid {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	return out
}

func truncateMessage(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const suffix = "…（已截断）"
	if max <= len(suffix) {
		return suffix[:max]
	}
	cut := max - len(suffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

func reservedPodUIDs(claim *resourceapi.ResourceClaim) []string {
	if claim == nil {
		return nil
	}
	var pods []string
	for _, ref := range claim.Status.ReservedFor {
		if ref.APIGroup == "" && ref.Resource == "pods" && ref.UID != "" {
			pods = append(pods, string(ref.UID))
		}
	}
	return sortedUniqueStrings(pods)
}

func eventContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), eventTimeout)
}
