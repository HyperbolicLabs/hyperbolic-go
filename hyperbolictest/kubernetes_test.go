/*
Copyright 2026 Hyperbolic Labs, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package hyperbolictest

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	hyperbolic "github.com/HyperbolicLabs/hyperbolic-go"
)

// h100Cluster is a create for one 8x H100 node, the cheapest H100 offer.
func h100Cluster(name string) hyperbolic.CreateKubernetesClusterParams {
	p := hyperbolic.CreateKubernetesClusterParams{
		RequestID: uuid.New(),
		Name:      name,
	}
	p.Pool.Name = "workers"
	p.Pool.NodeCount = 1
	p.Pool.GPU.Class = "h100-sxm-legacy-ib"
	p.Pool.GPU.Count = 8
	return p
}

// condition returns the status of a cluster's condition, or "" without one.
func condition(status *hyperbolic.KubernetesClusterStatus, typ string) string {
	if status == nil || status.Conditions == nil {
		return ""
	}
	for _, c := range *status.Conditions {
		if c.Type == typ {
			return c.Status
		}
	}
	return ""
}

func phase(status *hyperbolic.KubernetesClusterStatus) string {
	if status == nil || status.Phase == nil {
		return ""
	}
	return *status.Phase
}

func getCluster(ctx context.Context, t *testing.T, c *hyperbolic.Client, name string) *hyperbolic.KubernetesClusterWithOwner {
	t.Helper()
	got, err := c.Kubernetes.GetCluster(ctx, hyperbolic.GetKubernetesClusterParams{Name: name})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return got
}

func kubeconfig(ctx context.Context, t *testing.T, c *hyperbolic.Client, name string) (string, bool) {
	t.Helper()
	got, err := c.Kubernetes.Kubeconfig(ctx, hyperbolic.GetKubernetesKubeconfigParams{Name: name})
	if err != nil {
		t.Fatalf("kubeconfig %s: %v", name, err)
	}
	if got.Kubeconfig.IsNull() {
		return "", false
	}
	v, err := got.Kubeconfig.Get()
	if err != nil {
		t.Fatalf("kubeconfig is neither null nor a string: %v", err)
	}
	return v, true
}

func TestKubernetesCatalog(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	offers, err := c.Kubernetes.GPUOffers(ctx)
	if err != nil || len(offers) != len(DefaultKubernetesGPUOffers()) {
		t.Fatalf("offers = %d, err %v", len(offers), err)
	}
	for i := 1; i < len(offers); i++ {
		if offers[i].PricePerGPUHour < offers[i-1].PricePerGPUHour {
			t.Errorf("offers are not cheapest first: %v before %v", offers[i-1].PricePerGPUHour, offers[i].PricePerGPUHour)
		}
	}
	classes, err := c.Kubernetes.ControlPlaneClasses(ctx)
	if err != nil || len(classes) != 2 {
		t.Fatalf("classes = %d, err %v", len(classes), err)
	}
	if classes[0].Metadata.Name != "aws-dedicated" {
		t.Fatalf("first (default) class = %q, want aws-dedicated", classes[0].Metadata.Name)
	}

	cheap := DefaultKubernetesGPUOffers()[2]
	cheap.PricePerGPUHour = 0.5
	s.SetKubernetesGPUOffers(DefaultKubernetesGPUOffers()[0], cheap)
	if offers, err = c.Kubernetes.GPUOffers(ctx); err != nil || len(offers) != 2 || offers[0].GPUClass != cheap.GPUClass {
		t.Fatalf("after SetKubernetesGPUOffers: %+v, err %v", offers, err)
	}
	// A cluster launches on the first class; callers do not choose one.
	s.SetKubernetesGPUOffers(DefaultKubernetesGPUOffers()...)
	s.SetKubernetesControlPlaneClasses(DefaultKubernetesControlPlaneClasses()[1])
	created, err := c.Kubernetes.CreateCluster(ctx, h100Cluster("hosted"))
	if err != nil {
		t.Fatal(err)
	}
	if created.Spec.ControlPlane.ClassRef != "kamaji-hosted" {
		t.Fatalf("create after SetKubernetesControlPlaneClasses: class %q, want kamaji-hosted", created.Spec.ControlPlane.ClassRef)
	}
	if list, err := c.Kubernetes.ListClusters(ctx); err != nil || list[0].ControlPlaneClass != "kamaji-hosted" {
		t.Fatalf("listed class = %+v, err %v; want kamaji-hosted", list, err)
	}
	s.SetKubernetesControlPlaneClasses()
	body := map[string]any{"requestId": uuid.NewString(), "name": "nowhere", "pool": map[string]any{"name": "w", "nodeCount": 1, "gpu": map[string]any{"class": "h100-sxm-legacy-ib", "count": 8}}}
	if status, _, _ := raw(t, s, http.MethodPost, PathKubernetesClusters, DefaultAPIKey, body); status != http.StatusInternalServerError {
		t.Fatalf("create with no classes: %d, want 500", status)
	}

	if status, body, _ := raw(t, s, http.MethodGet, PathKubernetesClusters, "", nil); status != http.StatusUnauthorized || body["code"] != "UNAUTHORIZED" {
		t.Errorf("clusters without a key: %d %v, want 401", status, body)
	}
}

// TestKubernetesClusterLifecycle follows a cluster from create to gone,
// through the client: create, poll until Ready, kubeconfig, scale, rename,
// delete.
func TestKubernetesClusterLifecycle(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	created, err := c.Kubernetes.CreateCluster(ctx, h100Cluster("train"))
	if err != nil {
		t.Fatal(err)
	}
	name := created.Metadata.Name
	if phase(created.Status) != ClusterPhasePending || condition(created.Status, "Ready") != "False" {
		t.Fatalf("created cluster is %q, Ready %q; want Pending, not Ready", phase(created.Status), condition(created.Status, "Ready"))
	}
	pools := *created.Spec.Pools
	if len(pools) != 1 || pools[0].Name == "workers" || pools[0].NodeCount != 1 || *pools[0].Region != "us-central-3" {
		t.Fatalf("pools = %+v; want one server-named pool pinned to the offer's region", pools)
	}
	if (*created.Metadata.Annotations)["hyperbolic.ai/display-name"] != "train" {
		t.Errorf("annotations = %v; want the display name", *created.Metadata.Annotations)
	}
	if _, ok := kubeconfig(ctx, t, c, name); ok {
		t.Fatal("a Pending cluster has a kubeconfig; want null")
	}

	// The control plane comes up one read before the cluster is Ready.
	got := getCluster(ctx, t, c, name)
	if phase(got.Status) != ClusterPhaseProvisioningWorkers || condition(got.Status, "Ready") != "False" ||
		condition(got.Status, "ControlPlaneReady") != "True" {
		t.Fatalf("first read: phase %q, Ready %q", phase(got.Status), condition(got.Status, "Ready"))
	}
	if owner, err := got.Owner.Get(); err != nil || owner.UserID == "" || !owner.OrgID.IsNull() {
		t.Errorf("owner = %+v, err %v", owner, err)
	}
	cfg, ok := kubeconfig(ctx, t, c, name)
	if !ok || !strings.Contains(cfg, "server: https://"+*got.Status.ControlPlaneEndpoint) || !strings.Contains(cfg, "current-context: "+name) {
		t.Fatalf("kubeconfig once the control plane is up:\n%s", cfg)
	}
	got = getCluster(ctx, t, c, name)
	if phase(got.Status) != ClusterPhaseRunning || condition(got.Status, "Ready") != "True" || *got.Status.ReadyWorkers != "1/1" {
		t.Fatalf("second read: phase %q, Ready %q", phase(got.Status), condition(got.Status, "Ready"))
	}
	list, err := c.Kubernetes.ListClusters(ctx)
	if err != nil || len(list) != 1 || !list[0].Ready || !list[0].Operational || list[0].DesiredGPUCount != 8 {
		t.Fatalf("list = %+v, err %v", list, err)
	}

	// Scale up 1 -> 2. The change is in flight until the next read.
	pool := pools[0].Name
	scaled, err := c.Kubernetes.ScaleNodePool(ctx, hyperbolic.ScaleKubernetesNodePoolParams{Name: name, PoolName: pool, NodeCount: 2, ExpectedNodeCount: 1})
	if err != nil || !scaled.Resized || (*scaled.Spec.Pools)[0].NodeCount != 2 {
		t.Fatalf("scale = %+v, err %v", scaled, err)
	}
	if condition(scaled.Status, "ScaleInProgress") != "True" {
		t.Errorf("a scale-up in flight has no ScaleInProgress condition")
	}
	list, err = c.Kubernetes.ListClusters(ctx)
	if err != nil || !list[0].Scaling || !list[0].Operational {
		t.Fatalf("list while scaling = %+v, err %v", list, err)
	}
	if state, err := list[0].Pools[0].Scale.MustGet().AsNodePoolScalingUp(); err != nil || state.From != 1 || state.To != 2 {
		t.Errorf("scale state = %+v, err %v", state, err)
	}
	_, err = c.Kubernetes.ScaleNodePool(ctx, hyperbolic.ScaleKubernetesNodePoolParams{Name: name, PoolName: pool, NodeCount: 3, ExpectedNodeCount: 2})
	if hyperbolic.StatusCode(err) != http.StatusConflict || !hyperbolic.HasCode(err, "CONFLICT") {
		t.Fatalf("a second scale-up before the first settled: err = %v, want 409 CONFLICT", err)
	}
	got = getCluster(ctx, t, c, name)
	if condition(got.Status, "Ready") != "True" || *got.Status.ReadyWorkers != "2/2" || condition(got.Status, "ScaleInProgress") != "" {
		t.Fatalf("after the scale settled: Ready %q, workers %s", condition(got.Status, "Ready"), *got.Status.ReadyWorkers)
	}

	renamed, err := c.Kubernetes.RenameCluster(ctx, hyperbolic.RenameKubernetesClusterParams{Name: name, DisplayName: " trainer "})
	if err != nil || renamed.Metadata.Name != name || (*renamed.Metadata.Annotations)["hyperbolic.ai/display-name"] != "trainer" {
		t.Fatalf("rename = %+v, err %v", renamed, err)
	}
	if list, err = c.Kubernetes.ListClusters(ctx); err != nil || list[0].DisplayName == nil || *list[0].DisplayName != "trainer" {
		t.Fatalf("list after rename = %+v, err %v", list, err)
	}

	deleted, err := c.Kubernetes.DeleteCluster(ctx, hyperbolic.DeleteKubernetesClusterParams{Name: name})
	if err != nil || deleted.CleanupPending {
		t.Fatalf("delete = %+v, err %v", deleted, err)
	}
	if _, err = c.Kubernetes.DeleteCluster(ctx, hyperbolic.DeleteKubernetesClusterParams{Name: name}); err != nil {
		t.Fatalf("deleting a terminating cluster again: %v", err)
	}
	if list, err = c.Kubernetes.ListClusters(ctx); err != nil || len(list) != 1 || !list[0].Terminating {
		t.Fatalf("list while terminating = %+v, err %v", list, err)
	}
	got = getCluster(ctx, t, c, name)
	if got.Metadata.DeletionTimestamp == nil {
		t.Fatal("a terminating cluster has no deletionTimestamp")
	}
	_, err = c.Kubernetes.GetCluster(ctx, hyperbolic.GetKubernetesClusterParams{Name: name})
	if !hyperbolic.IsNotFound(err) || !hyperbolic.HasCode(err, hyperbolic.CodeNotFound) {
		t.Fatalf("read after teardown: err = %v, want 404 NOT_FOUND", err)
	}
	if list, err = c.Kubernetes.ListClusters(ctx); err != nil || len(list) != 0 {
		t.Fatalf("list after teardown = %+v, err %v", list, err)
	}
	if _, err = c.Kubernetes.DeleteCluster(ctx, hyperbolic.DeleteKubernetesClusterParams{Name: name}); !hyperbolic.IsNotFound(err) {
		t.Fatalf("deleting a gone cluster: err = %v, want not found", err)
	}
	if _, err = c.Kubernetes.Kubeconfig(ctx, hyperbolic.GetKubernetesKubeconfigParams{Name: name}); !hyperbolic.IsNotFound(err) {
		t.Fatalf("kubeconfig of a gone cluster: err = %v, want not found", err)
	}
}

func TestKubernetesCreateIsIdempotentOnRequestID(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	params := h100Cluster("train")
	first, err := c.Kubernetes.CreateCluster(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	// The same body, with the default it omitted spelled out, is the same launch.
	params.ControlPlaneReplicas = hyperbolic.Ptr(hyperbolic.CreateKubernetesClusterParamsControlPlaneReplicasN3)
	again, err := c.Kubernetes.CreateCluster(ctx, params)
	if err != nil || again.Metadata.Name != first.Metadata.Name {
		t.Fatalf("replay = %+v, err %v; want %s", again, err, first.Metadata.Name)
	}
	if n := len(s.Clusters()); n != 1 {
		t.Fatalf("%d clusters after a replay; want 1", n)
	}

	params.Pool.NodeCount = 2
	_, err = c.Kubernetes.CreateCluster(ctx, params)
	if hyperbolic.StatusCode(err) != http.StatusConflict || !hyperbolic.HasCode(err, "CONFLICT") {
		t.Fatalf("same requestId, another body: err = %v, want 409 CONFLICT", err)
	}
	if n := len(s.Clusters()); n != 1 {
		t.Fatalf("%d clusters after a conflicting replay; want 1", n)
	}

	// A launch that was deleted is cancelled: replaying it doesn't bring it back.
	params.Pool.NodeCount = 1
	if _, err = c.Kubernetes.DeleteCluster(ctx, hyperbolic.DeleteKubernetesClusterParams{Name: first.Metadata.Name}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Kubernetes.CreateCluster(ctx, params); !hyperbolic.HasCode(err, "CONFLICT") {
		t.Fatalf("replay of a deleted launch: err = %v, want CONFLICT", err)
	}
	if !s.FinishClusterDeletion(first.Metadata.Name) {
		t.Fatal("FinishClusterDeletion found no deleted cluster")
	}
	if _, err = c.Kubernetes.CreateCluster(ctx, params); !hyperbolic.HasCode(err, "CONFLICT") {
		t.Fatalf("replay of a gone launch: err = %v, want CONFLICT", err)
	}
}

// A create that fails after the cluster was created is retried by the client,
// because it is keyed by requestId, and the retry returns that cluster.
func TestKubernetesCreateRetriedAfterCommit(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	s.InjectFault(Fault{Method: http.MethodPost, Path: PathKubernetesClusters, Status: http.StatusBadGateway, AfterCommit: true})

	created, err := c.Kubernetes.CreateCluster(context.Background(), h100Cluster("train"))
	if err != nil {
		t.Fatal(err)
	}
	if n := s.Requests(http.MethodPost, PathKubernetesClusters); n != 2 {
		t.Errorf("create sent %d times; want 2", n)
	}
	if got := s.Clusters(); len(got) != 1 || got[0].Metadata.Name != created.Metadata.Name {
		t.Fatalf("clusters = %+v; want only %s", got, created.Metadata.Name)
	}
}

func TestKubernetesCreateValidates(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		change func(*hyperbolic.CreateKubernetesClusterParams)
		code   string
	}{
		{"name not a DNS label", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Name = "Train_1" }, "BAD_REQUEST"},
		{"name too long", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Name = strings.Repeat("a", 64) }, "BAD_REQUEST"},
		{"pool name not a DNS label", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.Name = "-workers" }, "BAD_REQUEST"},
		{"no nodes", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.NodeCount = 0 }, "BAD_REQUEST"},
		{"too many nodes", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.NodeCount = 65 }, "BAD_REQUEST"},
		{"too many GPUs", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.GPU.Count = 9 }, "BAD_REQUEST"},
		{"partial node", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.GPU.Count = 4 }, "BAD_REQUEST"},
		{"not a version", func(p *hyperbolic.CreateKubernetesClusterParams) { p.KubernetesVersion = hyperbolic.Ptr("latest") }, "BAD_REQUEST"},
		{"unknown GPU class", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.GPU.Class = "a100" }, "BAD_REQUEST"},
		{"no offer in region", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.Region = hyperbolic.Ptr("eu-west-1") }, "BAD_REQUEST"},
		{"unknown local disk", func(p *hyperbolic.CreateKubernetesClusterParams) {
			p.LocalDisk = hyperbolic.Ptr(hyperbolic.CreateKubernetesClusterParamsLocalDisk("raid"))
		}, "BAD_REQUEST"},
		{"two replicas", func(p *hyperbolic.CreateKubernetesClusterParams) {
			p.ControlPlaneReplicas = hyperbolic.Ptr(hyperbolic.CreateKubernetesClusterParamsControlPlaneReplicas(2))
		}, "BAD_REQUEST"},
		// 64 nodes of 8 H100s cost $1,408 an hour; the account has $1,000.
		{"balance", func(p *hyperbolic.CreateKubernetesClusterParams) { p.Pool.NodeCount = 64 }, hyperbolic.CodeInsufficientBalance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := h100Cluster("train")
			tc.change(&p)
			_, err := c.Kubernetes.CreateCluster(ctx, p)
			if hyperbolic.StatusCode(err) != http.StatusBadRequest || !hyperbolic.HasCode(err, tc.code) {
				t.Fatalf("err = %v, want 400 %s", err, tc.code)
			}
		})
	}
	body := map[string]any{"name": "train", "pool": map[string]any{"name": "w", "nodeCount": 1, "gpu": map[string]any{"class": "h100-sxm-legacy-ib", "count": 8}}}
	if status, _, _ := raw(t, s, http.MethodPost, PathKubernetesClusters, DefaultAPIKey, body); status != http.StatusBadRequest {
		t.Errorf("create without requestId: %d, want 400", status)
	}
	body["requestId"] = "not-a-uuid"
	if status, _, _ := raw(t, s, http.MethodPost, PathKubernetesClusters, DefaultAPIKey, body); status != http.StatusBadRequest {
		t.Errorf("create with a malformed requestId: %d, want 400", status)
	}
	if _, err := c.Kubernetes.GetCluster(ctx, hyperbolic.GetKubernetesClusterParams{Name: "Not_A_Label"}); hyperbolic.StatusCode(err) != http.StatusBadRequest {
		t.Errorf("get with a malformed name: err = %v, want 400", err)
	}
	if n := len(s.Clusters()); n != 0 {
		t.Fatalf("%d clusters created by failed requests", n)
	}

	// A launch rejected for a reason other than its requestId can be fixed
	// and sent again with a new one.
	p := h100Cluster("train")
	p.LocalDisk = hyperbolic.Ptr(hyperbolic.CreateKubernetesClusterParamsLocalDiskTopolvm)
	p.KubernetesVersion = hyperbolic.Ptr("v1.34.2")
	p.AddOns = &[]string{"gpu-operator"}
	created, err := c.Kubernetes.CreateCluster(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if created.Spec.Storage.LocalDisk != "topolvm" || *created.Spec.KubernetesVersion != "v1.34.2" || len(*created.Spec.AddOns) != 1 ||
		created.Spec.ControlPlane.Machine == nil || *created.Spec.ControlPlane.Replicas != 3 {
		t.Errorf("spec = %+v", created.Spec)
	}
}

func TestKubernetesScaleChecks(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	created, err := c.Kubernetes.CreateCluster(ctx, h100Cluster("train"))
	if err != nil {
		t.Fatal(err)
	}
	name, pool := created.Metadata.Name, (*created.Spec.Pools)[0].Name
	scale := func(poolName string, nodes, expected int) (*hyperbolic.ScaleKubernetesNodePoolResponse, error) {
		return c.Kubernetes.ScaleNodePool(ctx, hyperbolic.ScaleKubernetesNodePoolParams{Name: name, PoolName: poolName, NodeCount: nodes, ExpectedNodeCount: expected})
	}

	if _, err = scale(pool, 2, 1); hyperbolic.StatusCode(err) != http.StatusBadRequest {
		t.Fatalf("scaling a cluster that isn't running: err = %v, want 400", err)
	}
	if !s.SetClusterPhase(name, ClusterPhaseRunning) {
		t.Fatal("SetClusterPhase found no cluster")
	}
	if _, err = scale("other", 2, 1); !hyperbolic.IsNotFound(err) {
		t.Fatalf("scaling an unknown pool: err = %v, want not found", err)
	}
	if _, err = scale(pool, 3, 2); hyperbolic.StatusCode(err) != http.StatusConflict || !hyperbolic.HasCode(err, hyperbolic.CodeConflict) {
		t.Fatalf("scaling from a stale count: err = %v, want 409 CONFLICT", err)
	}
	if _, err = scale(pool, 65, 1); hyperbolic.StatusCode(err) != http.StatusBadRequest {
		t.Fatalf("scaling past 64 nodes: err = %v, want 400", err)
	}
	if got, err := scale(pool, 1, 5); err != nil || got.Resized {
		t.Fatalf("scaling to the current count = %+v, err %v; want resized false", got, err)
	}
	s.SetBalance(1_000, 0) // $10 doesn't cover another 8x H100 node at $22/hour
	if _, err = scale(pool, 2, 1); !hyperbolic.HasCode(err, hyperbolic.CodeInsufficientBalance) {
		t.Fatalf("scale-up without the balance: err = %v", err)
	}
	s.SetBalance(100_000, 0)
	if _, err = scale(pool, 3, 1); err != nil {
		t.Fatal(err)
	}
	// Scaling down is allowed while a scale-up is still in flight.
	got, err := scale(pool, 2, 3)
	if err != nil || !got.Resized {
		t.Fatalf("scale-down = %+v, err %v", got, err)
	}
	list, err := c.Kubernetes.ListClusters(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := list[0].Pools[0].Scale.MustGet().AsNodePoolScalingUp(); err != nil || state.From != 1 || state.To != 2 {
		t.Errorf("scale state = %+v, err %v; want 1 -> 2", state, err)
	}
	if _, err = c.Kubernetes.DeleteCluster(ctx, hyperbolic.DeleteKubernetesClusterParams{Name: name}); err != nil {
		t.Fatal(err)
	}
	if _, err = scale(pool, 1, 2); hyperbolic.StatusCode(err) != http.StatusBadRequest {
		t.Fatalf("scaling a terminating cluster: err = %v, want 400", err)
	}
}

// TestKubernetesScaleCancel withdraws a scale-up waiting for capacity, as the
// API's cancel flag does: only a blocked increase can be withdrawn, and a
// retried cancel is a 409 CONFLICT.
func TestKubernetesScaleCancel(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	created, err := c.Kubernetes.CreateCluster(ctx, h100Cluster("train"))
	if err != nil {
		t.Fatal(err)
	}
	name, pool := created.Metadata.Name, (*created.Spec.Pools)[0].Name
	s.SetClusterPhase(name, ClusterPhaseRunning)
	scale := func(nodes, expected int, cancel bool) (*hyperbolic.ScaleKubernetesNodePoolResponse, error) {
		p := hyperbolic.ScaleKubernetesNodePoolParams{Name: name, PoolName: pool, NodeCount: nodes, ExpectedNodeCount: expected}
		if cancel {
			p.Cancel = hyperbolic.Ptr(true)
		}
		return c.Kubernetes.ScaleNodePool(ctx, p)
	}
	conflict := func(what string, err error) {
		t.Helper()
		if hyperbolic.StatusCode(err) != http.StatusConflict || !hyperbolic.HasCode(err, hyperbolic.CodeConflict) {
			t.Fatalf("%s: err = %v, want 409 CONFLICT", what, err)
		}
	}

	_, err = scale(1, 1, true)
	conflict("cancel with nothing waiting", err)
	if !s.SetClusterCapacity(name, false) || s.SetClusterCapacity("nope", false) {
		t.Fatal("SetClusterCapacity reported the wrong clusters")
	}
	if _, err = scale(3, 1, false); err != nil {
		t.Fatal(err)
	}
	got := getCluster(ctx, t, c, name)
	pools := *got.Status.Pools
	if pools[0].BlockedReason == nil || *pools[0].SettledNodes != 1 {
		t.Fatalf("a scale-up without capacity settled: %+v", pools[0])
	}
	list, err := c.Kubernetes.ListClusters(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := list[0].Pools[0].Scale.MustGet().AsNodePoolScaleBlocked(); err != nil || !state.Capacity || state.From != 1 || state.To != 3 {
		t.Fatalf("scale state = %+v, err %v; want blocked 1 -> 3 on capacity", state, err)
	}
	_, err = scale(3, 3, true)
	conflict("cancel to the requested count", err)
	if got, err := scale(1, 3, true); err != nil || !got.Resized {
		t.Fatalf("cancel = %+v, err %v", got, err)
	}
	_, err = scale(1, 3, true)
	conflict("retried cancel", err)
	if got = getCluster(ctx, t, c, name); (*got.Spec.Pools)[0].NodeCount != 1 || (*got.Status.Pools)[0].BlockedReason != nil {
		t.Fatalf("after the cancel: spec %+v, status %+v", (*got.Spec.Pools)[0], (*got.Status.Pools)[0])
	}

	// Capacity returning lets a waiting increase settle.
	if _, err = scale(2, 1, false); err != nil {
		t.Fatal(err)
	}
	s.SetClusterCapacity(name, true)
	if got = getCluster(ctx, t, c, name); *(*got.Status.Pools)[0].SettledNodes != 2 {
		t.Fatalf("with capacity back, settled = %d, want 2", *(*got.Status.Pools)[0].SettledNodes)
	}
}

func TestKubernetesLifecycleKnobs(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	s.SetClusterReadyAfter(0)
	s.SetClusterTeardownAfter(0)
	created, err := c.Kubernetes.CreateCluster(ctx, h100Cluster("train"))
	if err != nil {
		t.Fatal(err)
	}
	name := created.Metadata.Name
	for range 5 {
		if got := getCluster(ctx, t, c, name); phase(got.Status) != ClusterPhasePending {
			t.Fatalf("phase = %q with SetClusterReadyAfter(0); want Pending", phase(got.Status))
		}
	}

	if s.SetClusterPhase(name, "Bogus") || s.SetClusterPhase("no-such-cluster", ClusterPhaseRunning) {
		t.Fatal("SetClusterPhase accepted an unknown phase or cluster")
	}
	s.SetClusterPhase(name, ClusterPhaseFailed)
	got := getCluster(ctx, t, c, name)
	if phase(got.Status) != ClusterPhaseFailed || condition(got.Status, "Ready") != "False" {
		t.Fatalf("after SetClusterPhase(Failed): phase %q", phase(got.Status))
	}
	if _, ok := kubeconfig(ctx, t, c, name); ok {
		t.Fatal("a cluster that failed before its control plane came up has a kubeconfig")
	}
	s.SetClusterPhase(name, ClusterPhaseRunning)
	if got = getCluster(ctx, t, c, name); condition(got.Status, "Ready") != "True" {
		t.Fatal("SetClusterPhase(Running) did not make the cluster Ready")
	}

	if _, err = c.Kubernetes.DeleteCluster(ctx, hyperbolic.DeleteKubernetesClusterParams{Name: name}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		getCluster(ctx, t, c, name) // still terminating with SetClusterTeardownAfter(0)
	}
	if !s.FinishClusterDeletion(name) || s.FinishClusterDeletion(name) {
		t.Fatal("FinishClusterDeletion did not end the teardown exactly once")
	}
	if _, err = c.Kubernetes.GetCluster(ctx, hyperbolic.GetKubernetesClusterParams{Name: name}); !hyperbolic.IsNotFound(err) {
		t.Fatalf("after FinishClusterDeletion: err = %v, want not found", err)
	}

	// The knobs apply to clusters created afterwards.
	s.SetClusterReadyAfter(1)
	created, err = c.Kubernetes.CreateCluster(ctx, h100Cluster("serve"))
	if err != nil {
		t.Fatal(err)
	}
	if got = getCluster(ctx, t, c, created.Metadata.Name); condition(got.Status, "Ready") != "True" {
		t.Fatalf("with SetClusterReadyAfter(1) the first read is %q", phase(got.Status))
	}
}

// The hosted class has no control-plane nodes and its own default version.
func TestKubernetesHostedControlPlane(t *testing.T) {
	s := NewServer(t)
	c := s.Client(t)
	ctx := context.Background()

	// Every cluster launches on the first class.
	s.SetKubernetesControlPlaneClasses(DefaultKubernetesControlPlaneClasses()[1], DefaultKubernetesControlPlaneClasses()[0])
	// kamaji-hosted lists supportedMinors ["1.35"].
	p := h100Cluster("hosted")
	p.KubernetesVersion = hyperbolic.Ptr("v1.34.2")
	if _, err := c.Kubernetes.CreateCluster(ctx, p); hyperbolic.StatusCode(err) != http.StatusBadRequest {
		t.Fatalf("create with a minor the class does not support: err = %v, want 400", err)
	}
	p.KubernetesVersion = nil
	created, err := c.Kubernetes.CreateCluster(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if created.Spec.ControlPlane.Machine != nil || *created.Spec.KubernetesVersion != "v1.35.7" {
		t.Errorf("spec = %+v", created.Spec)
	}
	s.SetClusterPhase(created.Metadata.Name, ClusterPhaseRunning)
	list, err := c.Kubernetes.ListClusters(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cp := list[0].ControlPlaneNodes.MustGet(); cp.Ready != 0 || cp.Desired != 3 || !list[0].Ready {
		t.Errorf("hosted control plane nodes = %+v, ready %v; want 0/3 and ready", cp, list[0].Ready)
	}

	// kamaji-hosted has no SSO, so the API hands out no kubeconfig for it.
	_, err = c.Kubernetes.Kubeconfig(ctx, hyperbolic.GetKubernetesKubeconfigParams{Name: created.Metadata.Name})
	if hyperbolic.StatusCode(err) != http.StatusPreconditionFailed || !hyperbolic.HasCode(err, hyperbolic.CodePreconditionFailed) {
		t.Errorf("kubeconfig of a class without SSO: err = %v; want 412 %s", err, hyperbolic.CodePreconditionFailed)
	}
	s.SetKubernetesClassesWithoutSSO()
	if _, ok := kubeconfig(ctx, t, c, created.Metadata.Name); !ok {
		t.Error("with SSO on its class, a Running hosted cluster has no kubeconfig")
	}
}
