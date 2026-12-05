package node

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
)

type lookup struct {
	servers map[string]int64
	calls   int
}

func (l *lookup) ServerIDByName(_ context.Context, name string) (int64, error) {
	l.calls++
	if id, ok := l.servers[name]; ok {
		return id, nil
	}
	return 0, hetzner.ErrServerNotFound
}

func TestResolveServerID(t *testing.T) {
	servers := map[string]int64{"node-1": 101, "edge-a": 201}
	cases := []struct {
		name      string
		state     State
		want      int64
		source    string
		wantCalls int
		wantErr   string
	}{
		{name: "annotation with ID wins over everything",
			state: State{Found: true, ProviderID: "hcloud://7",
				Annotations: map[string]string{ServerIDKey: "55"}, Labels: map[string]string{ServerIDKey: "66"}},
			want: 55, source: "annotation " + ServerIDKey},
		{name: "label with ID",
			state: State{Found: true, Labels: map[string]string{ServerIDKey: "66"}},
			want:  66, source: "label " + ServerIDKey},
		{name: "annotation with server name",
			state: State{Found: true, ProviderID: "hcloud://7", Annotations: map[string]string{ServerNameKey: "edge-a"}},
			want:  201, source: "annotation " + ServerNameKey, wantCalls: 1},
		{name: "provider ID of the Hetzner CCM, no API call",
			state: State{Found: true, ProviderID: "hcloud://4711"},
			want:  4711, source: "spec.providerID"},
		{name: "foreign provider ID falls back to the node name",
			state: State{Found: true, ProviderID: "rke2://node-1"},
			want:  101, source: "node name", wantCalls: 1},
		{name: "no provider ID falls back to the node name",
			state: State{Found: true},
			want:  101, source: "node name", wantCalls: 1},
		{name: "invalid ID in annotation",
			state:   State{Found: true, Annotations: map[string]string{ServerIDKey: "abc"}},
			wantErr: "is not a server ID"},
		{name: "invalid provider ID",
			state:   State{Found: true, ProviderID: "hcloud://abc"},
			wantErr: "no valid server ID"},
		{name: "node not found", state: State{}, wantErr: "not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := &lookup{servers: servers}
			id, source, err := ResolveServerID(context.Background(), "node-1", tc.state, l)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil || id != tc.want || source != tc.source || l.calls != tc.wantCalls {
				t.Fatalf("got id=%d source=%q calls=%d err=%v", id, source, l.calls, err)
			}
		})
	}

	_, _, err := ResolveServerID(context.Background(), "node-9", State{Found: true}, &lookup{servers: servers})
	if !errors.Is(err, hetzner.ErrServerNotFound) || !strings.Contains(err.Error(), ServerNameKey) {
		t.Fatalf("expected a helpful not-found error, got %v", err)
	}
}

func TestWatcherFollowsCordon(t *testing.T) {
	own := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1", Annotations: map[string]string{ServerIDKey: "55"}},
		Spec:       corev1.NodeSpec{ProviderID: "hcloud://101"},
	}
	other := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: corev1.NodeSpec{Unschedulable: true}}
	client := fake.NewClientset(own, other)

	var mu sync.Mutex
	var seen []State
	w, err := NewWatcher(client, "node-1", func(s State) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, s)
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	if !w.WaitForSync(ctx) {
		t.Fatal("no sync")
	}

	state := w.State()
	if !state.Found || state.Unschedulable || state.ProviderID != "hcloud://101" || state.Annotations[ServerIDKey] != "55" {
		t.Fatalf("unexpected initial state: %+v", state)
	}

	cordoned := own.DeepCopy()
	cordoned.Spec.Unschedulable = true
	if _, err := client.CoreV1().Nodes().Update(ctx, cordoned, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !w.State().Unschedulable {
		if time.Now().After(deadline) {
			t.Fatal("cordon not noticed")
		}
		time.Sleep(2 * time.Millisecond)
	}

	if err := client.CoreV1().Nodes().Delete(ctx, "node-1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	for w.State().Found {
		if time.Now().After(deadline) {
			t.Fatal("deletion not noticed")
		}
		time.Sleep(2 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 3 {
		t.Fatalf("expected at least three callbacks, got %d", len(seen))
	}
}
