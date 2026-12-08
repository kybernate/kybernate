package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// Labels and annotations on the pods of a model. The annotations are those
// of the node agent, see package workload.
const (
	LabelModel        = "kybernate.io/model"
	LabelRole         = "kybernate.io/role"
	LabelTemplateHash = "kybernate.io/template-hash"

	annotationRestoreFrom = "kybernate.io/restore-from"
	annotationStandby     = "kybernate.io/standby"
	annotationKeepImage   = "kybernate.io/keep-image"
	conditionGPUReady     = corev1.PodConditionType("kybernate.io/gpu-ready")
	// ResourceName is the extended resource of Kybernate's GPU leases.
	ResourceName = corev1.ResourceName("kybernate.io/gpu")
)

// gpuCount is the number of GPUs a pod of the template requests.
func gpuCount(t *corev1.PodTemplateSpec) int32 {
	var n int64
	for _, c := range t.Spec.Containers {
		if q, ok := c.Resources.Limits[ResourceName]; ok {
			n += q.Value()
		} else if q, ok := c.Resources.Requests[ResourceName]; ok {
			n += q.Value()
		}
	}
	return int32(n)
}

// templateHash identifies what an image depends on: the template and the
// port. Every node builds its own image of it.
func templateHash(m *v1alpha1.Model) string {
	b, _ := json.Marshal(struct {
		T corev1.PodTemplateSpec
		P int32
	}{m.Spec.Template, port(m)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:10]
}

func port(m *v1alpha1.Model) int32 {
	if m.Spec.Port > 0 {
		return m.Spec.Port
	}
	return 8000
}

// servedNames are the names the model serves: its own and ServedNames.
func servedNames(m *v1alpha1.Model) []string {
	out := []string{m.Name}
	for _, n := range m.Spec.ServedNames {
		if n != "" && n != m.Name {
			out = append(out, n)
		}
	}
	return out
}

// keyHashes are the hashes of the model's API keys.
func keyHashes(m *v1alpha1.Model) []string {
	out := make([]string, 0, len(m.Spec.Access.APIKeys))
	for _, k := range m.Spec.Access.APIKeys {
		out = append(out, k.SHA256)
	}
	return out
}

// buildPodName is the name of the build pod on a node and thus of the
// node's image. It contains the model's UID, so that a later model of the
// same name and template never takes the image of an earlier one, and a
// short hash of the node, because pod names are unique in the namespace.
func buildPodName(m *v1alpha1.Model, hash, node string) string {
	uid := strings.ReplaceAll(string(m.UID), "-", "")
	if len(uid) > 5 {
		uid = uid[:5]
	}
	n := sha256.Sum256([]byte(node))
	return truncate(m.Name, 40) + "-" + hash[:8] + "-" + uid + "-" + hex.EncodeToString(n[:])[:5]
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.TrimRight(s[:n], "-.")
}

// newPod is a pod of the model in the given role on a node. image is the
// image to restore from, empty for the build pod.
func newPod(m *v1alpha1.Model, role v1alpha1.ReplicaRole, hash, image, node string) *corev1.Pod {
	t := m.Spec.Template.DeepCopy()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   m.Namespace,
			Labels:      t.Labels,
			Annotations: t.Annotations,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(m, v1alpha1.GroupVersion.WithKind("Model")),
			},
		},
		Spec: t.Spec,
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Labels[LabelModel] = m.Name
	pod.Labels[LabelRole] = string(role)
	pod.Labels[LabelTemplateHash] = hash
	switch role {
	case v1alpha1.RoleBuild:
		pod.Name = buildPodName(m, hash, node)
		pod.Annotations[annotationKeepImage] = "true"
	case v1alpha1.RoleStandby:
		pod.Name = truncate(m.Name, 56) + "-" + rand.String(5)
		pod.Annotations[annotationRestoreFrom] = image
		pod.Annotations[annotationStandby] = "true"
	default:
		pod.Name = truncate(m.Name, 56) + "-" + rand.String(5)
		pod.Annotations[annotationRestoreFrom] = image
	}
	pod.Spec.NodeName = node
	pod.Spec.NodeSelector = nil
	pod.Spec.Affinity = nil
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	gate := false
	for _, g := range pod.Spec.ReadinessGates {
		gate = gate || g.ConditionType == conditionGPUReady
	}
	if !gate {
		pod.Spec.ReadinessGates = append(pod.Spec.ReadinessGates, corev1.PodReadinessGate{ConditionType: conditionGPUReady})
	}
	return pod
}

// roleOf is the role of a pod of a model.
func roleOf(p *corev1.Pod) v1alpha1.ReplicaRole {
	return v1alpha1.ReplicaRole(p.Labels[LabelRole])
}

func podReady(p *corev1.Pod) bool {
	if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func podGone(p *corev1.Pod) bool {
	return p.DeletionTimestamp != nil || p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded
}

func podAddr(p *corev1.Pod, port int32) string {
	if p.Status.PodIP == "" {
		return ""
	}
	return net.JoinHostPort(p.Status.PodIP, strconv.Itoa(int(port)))
}

// podRequests is the number of kybernate.io/gpu a pod requests.
func podRequests(p *corev1.Pod) int64 {
	var n int64
	for _, c := range p.Spec.Containers {
		if q, ok := c.Resources.Limits[ResourceName]; ok {
			n += q.Value()
		} else if q, ok := c.Resources.Requests[ResourceName]; ok {
			n += q.Value()
		}
	}
	return n
}

// validate checks the template of a model.
func validate(m *v1alpha1.Model) error {
	if gpuCount(&m.Spec.Template) < 1 {
		return fmt.Errorf("the template requests no %s", ResourceName)
	}
	if rc := m.Spec.Template.Spec.RuntimeClassName; rc == nil || *rc == "" {
		return fmt.Errorf("the template needs the RuntimeClass of Kybernate")
	}
	if m.Spec.MinReplicas > max(m.Spec.MaxReplicas, 1) {
		return fmt.Errorf("minReplicas %d is above maxReplicas %d", m.Spec.MinReplicas, max(m.Spec.MaxReplicas, 1))
	}
	return nil
}
