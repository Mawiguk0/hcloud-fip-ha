// Package node watches the Node object of the node the agent runs on, and maps the node to its Hetzner server.
package node

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
)

const (
	// ServerIDKey is the annotation or label on a Node that sets the Hetzner server ID explicitly (FR-7).
	ServerIDKey = "hcloud-fip-ha/server-id"
	// ServerNameKey is the annotation or label on a Node that sets the Hetzner server name, for nodes whose
	// name differs from the name of the server.
	ServerNameKey = "hcloud-fip-ha/server-name"

	providerIDPrefix = "hcloud://"
)

// State is what the agent needs to know about its node.
type State struct {
	// Found is false as long as the Node object has not been seen, and after it was deleted.
	Found bool
	// Unschedulable is spec.unschedulable, i.e. the node is cordoned.
	Unschedulable bool
	ProviderID    string
	Labels        map[string]string
	Annotations   map[string]string
}

// Watcher keeps the State of one node up to date.
type Watcher struct {
	name     string
	informer cache.SharedIndexInformer
	onChange func(State)

	mu    sync.Mutex
	state State
}

// NewWatcher returns a Watcher for the node with the given name. onChange is called from the informer whenever
// the state may have changed; it must not block.
func NewWatcher(client kubernetes.Interface, name string, onChange func(State)) (*Watcher, error) {
	w := &Watcher{name: name, onChange: onChange}

	// Only the own node is listed and watched, and everything that is not needed is dropped before it reaches
	// the cache: a Node object with its image list is large.
	factory := informers.NewSharedInformerFactoryWithOptions(client, 10*time.Minute,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", name).String()
		}),
		informers.WithTransform(func(obj any) (any, error) {
			n, ok := obj.(*corev1.Node)
			if !ok {
				return obj, nil
			}
			return &corev1.Node{
				TypeMeta: n.TypeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name: n.Name, UID: n.UID, ResourceVersion: n.ResourceVersion,
					Labels: n.Labels, Annotations: n.Annotations,
				},
				Spec: corev1.NodeSpec{ProviderID: n.Spec.ProviderID, Unschedulable: n.Spec.Unschedulable},
			}, nil
		}),
	)
	w.informer = factory.Core().V1().Nodes().Informer()
	_, err := w.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { w.update(obj, false) },
		UpdateFunc: func(_, obj any) { w.update(obj, false) },
		DeleteFunc: func(obj any) { w.update(obj, true) },
	})
	if err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Watcher) update(obj any, deleted bool) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	n, ok := obj.(*corev1.Node)
	if !ok || n.Name != w.name {
		return
	}
	state := State{}
	if !deleted {
		state = State{
			Found:         true,
			Unschedulable: n.Spec.Unschedulable,
			ProviderID:    n.Spec.ProviderID,
			Labels:        n.Labels,
			Annotations:   n.Annotations,
		}
	}
	w.mu.Lock()
	w.state = state
	w.mu.Unlock()
	if w.onChange != nil {
		w.onChange(state)
	}
}

// Run starts the watch and blocks until ctx is done.
func (w *Watcher) Run(ctx context.Context) {
	w.informer.Run(ctx.Done())
}

// WaitForSync blocks until the first list has been processed. It returns false if ctx is done before that.
func (w *Watcher) WaitForSync(ctx context.Context) bool {
	return cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced)
}

// State returns the last known state of the node.
func (w *Watcher) State() State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

// ServerLookup is the part of the Hetzner client needed to map a node to a server.
type ServerLookup interface {
	ServerIDByName(ctx context.Context, name string) (int64, error)
}

var _ ServerLookup = hetzner.Client(nil)

// ResolveServerID maps a node to its Hetzner server (FR-7). In this order:
//
//  1. the annotation or label hcloud-fip-ha/server-id
//  2. the annotation or label hcloud-fip-ha/server-name, looked up through the API
//  3. spec.providerID, if it has the form hcloud://<id> (set by the Hetzner Cloud Controller Manager)
//  4. the node name, looked up through the API
//
// Only 2 and 4 cost an API request. The second return value says which source was used.
func ResolveServerID(ctx context.Context, nodeName string, state State, lookup ServerLookup) (int64, string, error) {
	if !state.Found {
		return 0, "", fmt.Errorf("node %q not found", nodeName)
	}
	if value, source := metadata(state, ServerIDKey); value != "" {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			return 0, "", fmt.Errorf("%s %s=%q is not a server ID", source, ServerIDKey, value)
		}
		return id, source + " " + ServerIDKey, nil
	}
	if value, source := metadata(state, ServerNameKey); value != "" {
		id, err := lookup.ServerIDByName(ctx, value)
		return id, source + " " + ServerNameKey, err
	}
	if rest, ok := strings.CutPrefix(state.ProviderID, providerIDPrefix); ok {
		id, err := strconv.ParseInt(rest, 10, 64)
		if err != nil || id <= 0 {
			return 0, "", fmt.Errorf("spec.providerID %q has no valid server ID", state.ProviderID)
		}
		return id, "spec.providerID", nil
	}
	// Any other provider ID (for example the one RKE2 or k3s set without a cloud controller manager) says
	// nothing about the Hetzner server, so the name decides.
	id, err := lookup.ServerIDByName(ctx, nodeName)
	if errors.Is(err, hetzner.ErrServerNotFound) {
		err = fmt.Errorf("%w (set the annotation %s or %s on the node if the names differ)", err, ServerIDKey, ServerNameKey)
	}
	return id, "node name", err
}

// metadata returns the value of an annotation, or else of a label, and where it was found.
func metadata(state State, key string) (value, source string) {
	if v := state.Annotations[key]; v != "" {
		return v, "annotation"
	}
	if v := state.Labels[key]; v != "" {
		return v, "label"
	}
	return "", ""
}
