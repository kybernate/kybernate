package gateway

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// victim is a running replica of another model that may give its GPUs.
type victim struct {
	model    types.NamespacedName
	pod      string
	gpus     int
	inflight int
	queued   int
	lastUsed time.Time
}

// victims are the running replicas of other models on the node that may
// end for this model, those to end first first. Only idle replicas, or for a
// first replica also busy ones of models without waiting requests, are
// victims, idle and long unused ones first.
func (a *Activator) victims(ctx context.Context, node string, key types.NamespacedName, first bool) ([]victim, error) {
	var victims []victim
	for _, u := range a.Router.AllUsage() {
		if u.Key == key {
			continue
		}
		replicas := 0
		for _, p := range u.Pods {
			if !p.Draining {
				replicas++
			}
		}
		for _, p := range u.Pods {
			if p.Node != node || !p.Ready || p.Draining {
				continue
			}
			// A model keeps its last replica while requests wait for it.
			if u.Queued > 0 && replicas <= 1 {
				continue
			}
			if !first && p.Inflight > 0 {
				continue
			}
			w := &v1alpha1.GPUWorkload{}
			if err := a.Client.Get(ctx, types.NamespacedName{Namespace: u.Key.Namespace, Name: p.Pod}, w); err != nil {
				continue
			}
			held := 0
			for _, c := range w.Status.Containers {
				held += len(c.LeasedGPUs)
			}
			if held == 0 {
				continue
			}
			victims = append(victims, victim{model: u.Key, pod: p.Pod, gpus: held, inflight: p.Inflight, queued: u.Queued, lastUsed: p.LastUsed})
		}
	}
	slices.SortFunc(victims, func(x, y victim) int {
		if (x.inflight == 0) != (y.inflight == 0) {
			if x.inflight == 0 {
				return -1
			}
			return 1
		}
		if x.inflight != y.inflight {
			return x.inflight - y.inflight
		}
		return x.lastUsed.Compare(y.lastUsed)
	})
	return victims, nil
}

// makeRoom ends replicas of other models on the node until count GPUs are
// free or will be once the ended ones are gone. It returns the ended pods.
func (a *Activator) makeRoom(ctx context.Context, node string, key types.NamespacedName, count int, first bool) ([]string, error) {
	free, err := a.freeGPUs(ctx, node)
	if err != nil {
		return nil, err
	}
	if free >= count {
		return nil, nil
	}
	victims, err := a.victims(ctx, node, key, first)
	if err != nil {
		return nil, err
	}
	var chosen []victim
	for _, v := range victims {
		if free >= count {
			break
		}
		chosen = append(chosen, v)
		free += v.gpus
	}
	if free < count {
		return nil, fmt.Errorf("%d GPUs needed on node %s, %d free or held by replicas that can end", count, node, free)
	}
	var ended []string
	for _, v := range chosen {
		if err := a.end(ctx, v.model, v.pod); err != nil {
			return ended, err
		}
		ended = append(ended, v.model.Namespace+"/"+v.pod)
		a.Metrics.ObserveEviction(v.model.String())
		a.Log.Info("ended a replica for another model", "node", node, "pod", v.model.Namespace+"/"+v.pod, "for", key.String())
	}
	return ended, nil
}

// end drains a replica and deletes its pod. Stateless replicas are not
// written anywhere; the model starts again from its standbys or image.
func (a *Activator) end(ctx context.Context, model types.NamespacedName, pod string) error {
	timeout := a.DrainTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	err := a.Router.Drain(dctx, model, pod)
	cancel()
	if err != nil && ctx.Err() != nil {
		a.Router.Undrain(model, pod)
		return err
	}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: model.Namespace, Name: pod}}
	grace := int64(5)
	if err := a.Client.Delete(ctx, p, &client.DeleteOptions{GracePeriodSeconds: &grace}); err != nil && !apierrors.IsNotFound(err) {
		a.Router.Undrain(model, pod)
		return fmt.Errorf("deleting %s: %w", pod, err)
	}
	return nil
}
