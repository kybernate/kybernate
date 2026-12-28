package workload

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/registry"
)

// The registry. Images of models move between nodes with the same profile:
// after a build the node agent pushes the image of the model, and a node
// the gateway asks through spec.fetchImages fetches it instead of building.
// Exported workloads go the same way, see migrate.go.

const (
	// LabelTemplateHash on a build pod is the hash of the model's template.
	LabelTemplateHash = "kybernate.io/template-hash"

	// fetchDir holds fetches in progress below the image directory, on the
	// same file system, so that a finished fetch is renamed into place.
	fetchDir = ".fetch"
	// maxTransfers is the number of transfers reported in the status.
	maxTransfers = 16
	// transferInterval is how often the agent looks for images to push.
	transferInterval = 30 * time.Second
	// transferTimeout bounds one push or fetch.
	transferTimeout = 2 * time.Hour
)

// imageRegistry records where an image is in the registry.
type imageRegistry struct {
	Reference string `json:"reference"`
	Digest    string `json:"digest,omitempty"`
	Fetched   bool   `json:"fetched,omitempty"`
}

// transferState is the registry side of the manager.
type transferState struct {
	started bool
	wake    chan struct{}
	fetches []v1alpha1.ImageFetch
	list    []v1alpha1.ImageTransfer
	// failed remembers fetches that failed, by pod and reference, so that
	// they are not tried again until the gateway asks anew.
	failed map[string]bool
	// bad are references whose fetch failed: a push of the same image
	// replaces them rather than trusting them.
	bad map[string]bool
	// reserved is the disk space running fetches have taken in the budget.
	reserved int64
}

func (m *Manager) profileHash() (string, error) {
	if m.Profile == nil {
		return "", errors.New("the node agent has no profile of this node")
	}
	p := m.Profile()
	if p == nil || !p.Complete || p.Hash == "" {
		missing := ""
		if p != nil {
			missing = ": " + strings.Join(p.Missing, ", ")
		}
		return "", fmt.Errorf("the profile of this node is incomplete%s, so it shares no images", missing)
	}
	return p.Hash, nil
}

// SetFetchImages sets the images to fetch from the registry, from the spec
// of the GPUNode. The agent calls it after every sync.
func (m *Manager) SetFetchImages(fetches []v1alpha1.ImageFetch) {
	m.init()
	if m.Registry == nil || m.ImageDir == "" {
		return
	}
	m.mu.Lock()
	m.startTransfers()
	changed := !slices.Equal(fetches, m.transfers.fetches)
	m.transfers.fetches = slices.Clone(fetches)
	// A fetch the gateway no longer asks for may be asked again later.
	for k := range m.transfers.failed {
		if !slices.ContainsFunc(fetches, func(f v1alpha1.ImageFetch) bool { return fetchKey(f) == k }) {
			delete(m.transfers.failed, k)
		}
	}
	m.mu.Unlock()
	if changed {
		m.wakeTransfers()
	}
}

// StartTransfers starts pushing images to the registry.
func (m *Manager) StartTransfers() {
	m.init()
	if m.Registry == nil || m.ImageDir == "" {
		return
	}
	m.mu.Lock()
	m.startTransfers()
	m.mu.Unlock()
}

func (m *Manager) startTransfers() {
	if m.transfers.started {
		return
	}
	m.transfers.started = true
	m.transfers.wake = make(chan struct{}, 1)
	m.transfers.failed = map[string]bool{}
	m.transfers.bad = map[string]bool{}
	go m.runTransfers(context.Background())
}

func (m *Manager) wakeTransfers() {
	m.mu.Lock()
	wake := m.transfers.wake
	m.mu.Unlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

func fetchKey(f v1alpha1.ImageFetch) string {
	return f.Namespace + "/" + f.Pod + "@" + f.Reference
}

// Transfers returns the recent transfers, newest first.
func (m *Manager) Transfers() []v1alpha1.ImageTransfer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.transfers.list)
}

// record adds or updates a transfer in the list.
func (m *Manager) record(t v1alpha1.ImageTransfer) {
	m.mu.Lock()
	i := slices.IndexFunc(m.transfers.list, func(o v1alpha1.ImageTransfer) bool {
		return o.Direction == t.Direction && o.Namespace == t.Namespace && o.Pod == t.Pod && o.Reference == t.Reference
	})
	if i >= 0 {
		m.transfers.list = slices.Delete(m.transfers.list, i, i+1)
	}
	m.transfers.list = append([]v1alpha1.ImageTransfer{t}, m.transfers.list...)
	if len(m.transfers.list) > maxTransfers {
		m.transfers.list = m.transfers.list[:maxTransfers]
	}
	m.mu.Unlock()
	m.changed()
}

// runTransfers fetches the wanted images and pushes new images of models,
// one transfer at a time.
func (m *Manager) runTransfers(ctx context.Context) {
	t := time.NewTicker(transferInterval)
	defer t.Stop()
	for {
		m.mu.Lock()
		fetches := slices.Clone(m.transfers.fetches)
		wake := m.transfers.wake
		m.mu.Unlock()
		for _, f := range fetches {
			m.fetchModelImage(ctx, f)
		}
		m.pushModelImages(ctx)
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-t.C:
		}
	}
}

// fetchModelImage fetches the image of a model unless it is on the disk or
// its fetch failed before.
func (m *Manager) fetchModelImage(ctx context.Context, f v1alpha1.ImageFetch) {
	if !namePattern.MatchString(f.Namespace) || !namePattern.MatchString(f.Pod) || !namePattern.MatchString(f.Model) {
		return
	}
	// Only images of the model itself: whoever may write the GPUNode must not
	// plant images of another repository or namespace.
	if !strings.HasPrefix(f.Reference, m.Registry.ModelRepository(f.Namespace, f.Model)+":") {
		m.Log.Warn("refusing to fetch an image from outside the repository of its model", "image", f.Namespace+"/"+f.Pod, "reference", f.Reference)
		return
	}
	dst := filepath.Join(m.ImageDir, f.Namespace, f.Pod)
	if metas, _ := filepath.Glob(filepath.Join(dst, "*", imageMetaFile)); len(metas) > 0 {
		return
	}
	m.mu.Lock()
	failed := m.transfers.failed[fetchKey(f)]
	m.mu.Unlock()
	if failed {
		return
	}
	owner := &metav1.OwnerReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Model", Name: f.Model, UID: f.ModelUID}
	err := m.fetch(ctx, f.Reference, f.Namespace, f.Pod, func(meta *imageMeta) {
		meta.Owner, meta.PodUID = owner, ""
	})
	if err != nil {
		m.mu.Lock()
		m.transfers.failed[fetchKey(f)] = true
		m.mu.Unlock()
	}
}

// fetch downloads the artifact ref into the image of namespace/name on
// this node: below the fetch directory first, checked against the digests
// and the node's profile, then renamed into place. adjust changes the
// description of every container of the image.
func (m *Manager) fetch(ctx context.Context, ref, namespace, name string, adjust func(*imageMeta)) error {
	start := m.now()
	t := v1alpha1.ImageTransfer{Direction: v1alpha1.TransferFetch, Namespace: namespace, Pod: name, Reference: ref,
		Phase: v1alpha1.TransferRunning, Time: &metav1.Time{Time: start}}
	m.record(t)
	fail := func(err error) error {
		t.Phase, t.Message, t.Seconds = v1alpha1.TransferFailed, err.Error(), seconds(m.now().Sub(start))
		m.record(t)
		m.mu.Lock()
		if m.transfers.bad == nil {
			m.transfers.bad = map[string]bool{}
		}
		m.transfers.bad[ref] = true
		m.mu.Unlock()
		m.Log.Warn("fetching an image from the registry failed", "image", namespace+"/"+name, "reference", ref, "error", err)
		return err
	}
	hash, err := m.profileHash()
	if err != nil {
		return fail(err)
	}
	if err := m.checkFetchBudget(); err != nil {
		return fail(err)
	}
	nsUID, err := m.namespaceUID(ctx, namespace)
	if err != nil {
		return fail(err)
	}
	stage := filepath.Join(m.ImageDir, fetchDir, namespace, name)
	_ = os.RemoveAll(stage)
	defer func() { _ = os.RemoveAll(stage) }()
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	var reserved int64
	defer func() { m.releaseDisk(reserved) }()
	res, err := m.Registry.Pull(ctx, ref, stage, func(a map[string]string, size int64) error {
		if p := a[registry.AnnotationProfile]; p != hash {
			return fmt.Errorf("the image was written on a node with the profile %q, this node has %q", p, hash)
		}
		if err := m.checkNamespaceBudget(namespace, size); err != nil {
			return err
		}
		if err := m.reserveDisk(size); err != nil {
			return err
		}
		reserved = size
		return nil
	})
	t.Bytes = res.Transferred
	if err != nil {
		return fail(err)
	}
	metas, _ := filepath.Glob(filepath.Join(stage, "*", imageMetaFile))
	if len(metas) == 0 {
		return fail(fmt.Errorf("%s holds no image of a container: %w", ref, registry.ErrCorrupt))
	}
	for _, p := range metas {
		dir := filepath.Dir(p)
		meta, err := readImageMeta(dir)
		if err != nil {
			return fail(fmt.Errorf("%w: %w", err, registry.ErrCorrupt))
		}
		meta.NamespaceUID = nsUID
		meta.Namespace, meta.Pod, meta.Container = namespace, name, filepath.Base(dir)
		meta.Keep, meta.Created, meta.Profile = true, m.now().UTC(), hash
		meta.Registry = &imageRegistry{Reference: ref, Digest: res.Digest, Fetched: true}
		if adjust != nil {
			adjust(meta)
		}
		if err := writeImageMeta(dir, meta); err != nil {
			return fail(err)
		}
	}
	dst := filepath.Join(m.ImageDir, namespace, name)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fail(err)
	}
	if err := os.Rename(stage, dst); err != nil {
		return fail(fmt.Errorf("moving the fetched image into place: %w", err))
	}
	t.Phase, t.Seconds = v1alpha1.TransferSucceeded, seconds(m.now().Sub(start))
	m.record(t)
	m.Log.Info("image fetched from the registry", "image", namespace+"/"+name, "reference", ref, "bytes", res.Size, "seconds", t.Seconds)
	return nil
}

// reserveDisk takes room for a fetch of size bytes in the disk budget, so
// that fetches never write more than the budget allows, also when several
// run at once.
func (m *Manager) reserveDisk(size int64) error {
	if m.DiskBudget <= 0 {
		return nil
	}
	// Walk the images outside the lock: the NRI handlers need it quickly.
	used := dirSize(m.ImageDir)
	m.mu.Lock()
	defer m.mu.Unlock()
	if used+m.transfers.reserved+size > m.DiskBudget {
		return fmt.Errorf("the image needs %s, but the disk budget of %s has only %s left", bytes(size), bytes(m.DiskBudget), bytes(max(0, m.DiskBudget-used-m.transfers.reserved)))
	}
	m.transfers.reserved += size
	return nil
}

func (m *Manager) releaseDisk(size int64) {
	if size == 0 {
		return
	}
	m.mu.Lock()
	m.transfers.reserved -= size
	m.mu.Unlock()
}

// checkFetchBudget refuses a fetch while the disk budget is exhausted.
func (m *Manager) checkFetchBudget() error {
	if m.DiskBudget <= 0 {
		return nil
	}
	if used := dirSize(m.ImageDir); used >= m.DiskBudget {
		return fmt.Errorf("the disk budget of %s is exhausted: images use %s", bytes(m.DiskBudget), bytes(used))
	}
	return nil
}

// pushModelImages pushes the kept images of models that are not in the
// registry yet.
func (m *Manager) pushModelImages(ctx context.Context) {
	if _, err := m.profileHash(); err != nil {
		return
	}
	pods, _ := filepath.Glob(filepath.Join(m.ImageDir, "*", "*"))
	for _, podDir := range pods {
		if strings.HasPrefix(filepath.Base(filepath.Dir(podDir)), ".") {
			continue
		}
		metas, _ := filepath.Glob(filepath.Join(podDir, "*", imageMetaFile))
		if len(metas) == 0 {
			continue
		}
		var first *imageMeta
		ok := true
		for _, p := range metas {
			meta, err := readImageMeta(filepath.Dir(p))
			if err != nil || !meta.Keep || meta.Registry != nil || meta.TemplateHash == "" || m.staleImage(meta) != "" ||
				meta.Owner == nil || meta.Owner.Kind != "Model" || meta.Owner.APIVersion != v1alpha1.GroupVersion.String() {
				ok = false
				break
			}
			if first == nil {
				first = meta
			}
		}
		if !ok || first == nil {
			continue
		}
		// The build pod must be gone: its image is complete then.
		if _, err := m.getPod(ctx, first.Namespace, first.Pod, first.PodUID); err == nil {
			continue
		}
		hash, err := m.profileHash()
		if err != nil {
			return
		}
		ref := m.Registry.ModelRef(first.Namespace, first.Owner.Name, first.TemplateHash, hash)
		_, _ = m.push(ctx, podDir, ref, first.Namespace, first.Pod, map[string]string{registry.AnnotationProfile: hash})
	}
}

// push uploads the image in podDir as ref, unless the registry has it, and
// records the reference in the image.
func (m *Manager) push(ctx context.Context, podDir, ref, namespace, name string, annotations map[string]string) (registry.Result, error) {
	start := m.now()
	t := v1alpha1.ImageTransfer{Direction: v1alpha1.TransferPush, Namespace: namespace, Pod: name, Reference: ref,
		Phase: v1alpha1.TransferRunning, Time: &metav1.Time{Time: start}}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	digest, err := m.Registry.Resolve(ctx, ref)
	m.mu.Lock()
	if m.transfers.bad[ref] {
		// A fetch of it failed here: replace it.
		digest = ""
	}
	m.mu.Unlock()
	var res registry.Result
	switch {
	case err != nil:
	case digest != "":
		// A node with the same profile pushed it already.
		res.Digest = digest
	default:
		m.record(t)
		res, err = m.Registry.Push(ctx, podDir, ref, annotations, containerFiles)
		t.Bytes = res.Transferred
	}
	if err != nil {
		t.Phase, t.Message, t.Seconds = v1alpha1.TransferFailed, err.Error(), seconds(m.now().Sub(start))
		m.record(t)
		m.Log.Warn("pushing an image to the registry failed", "image", namespace+"/"+name, "reference", ref, "error", err)
		return res, err
	}
	metas, _ := filepath.Glob(filepath.Join(podDir, "*", imageMetaFile))
	for _, p := range metas {
		dir := filepath.Dir(p)
		if meta, err := readImageMeta(dir); err == nil {
			meta.Registry = &imageRegistry{Reference: ref, Digest: res.Digest}
			_ = writeImageMeta(dir, meta)
		}
	}
	m.mu.Lock()
	delete(m.transfers.bad, ref)
	m.mu.Unlock()
	if digest == "" {
		t.Phase, t.Seconds = v1alpha1.TransferSucceeded, seconds(m.now().Sub(start))
		m.record(t)
		m.Log.Info("image pushed to the registry", "image", namespace+"/"+name, "reference", ref, "bytes", res.Transferred, "seconds", t.Seconds)
	} else {
		m.changed()
	}
	return res, nil
}

// containerFiles selects the files of the containers' images in a pod's
// directory, not the work directories of CRIU next to them.
func containerFiles(rel string) bool {
	top, _, _ := strings.Cut(rel, "/")
	return !strings.HasSuffix(top, ".work") && !strings.HasSuffix(top, ".restore") && strings.Contains(rel, "/")
}
