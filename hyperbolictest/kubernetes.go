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
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/oapi-codegen/nullable"

	hyperbolic "github.com/HyperbolicLabs/hyperbolic-go"
)

// Managed Kubernetes paths served by the fake. These operations merged in
// HyperbolicLabs/hyperbolic-monorepo#2208 and are not in the published spec
// yet, so the fake follows that merged version.
const (
	// PathKubernetesClusters lists (GET) and creates (POST) clusters.
	PathKubernetesClusters = "/v2/kubernetes/clusters"
	// PathKubernetesCluster reads one cluster (GET).
	PathKubernetesCluster             = "/v2/kubernetes/clusters/cluster"
	PathKubernetesKubeconfig          = "/v2/kubernetes/clusters/kubeconfig"
	PathKubernetesDeleteCluster       = "/v2/kubernetes/clusters/delete"
	PathKubernetesRenameCluster       = "/v2/kubernetes/clusters/rename"
	PathKubernetesScaleNodePool       = "/v2/kubernetes/clusters/pools/scale"
	PathKubernetesGPUOffers           = "/v2/kubernetes/gpu-offers"
	PathKubernetesControlPlaneClasses = "/v2/kubernetes/control-plane-classes"
)

// The phases a fake cluster goes through. The API reports a phase as a plain
// string in status.phase, and the conditions, Ready above all, are the precise
// signal.
const (
	// ClusterPhasePending is a cluster the create accepted and nothing has
	// been provisioned for yet. A create answers with it.
	ClusterPhasePending = "Pending"
	// ClusterPhaseProvisioning is a cluster whose control plane and workers
	// are coming up.
	ClusterPhaseProvisioning = "Provisioning"
	// ClusterPhaseProvisioningWorkers is a cluster whose control plane is up,
	// so it has an endpoint and a kubeconfig, while its workers come up.
	ClusterPhaseProvisioningWorkers = "ProvisioningWorkers"
	// ClusterPhaseRunning is a cluster whose Ready condition is True.
	ClusterPhaseRunning = "Running"
	// ClusterPhaseFailed is a cluster whose bring-up failed. It never
	// becomes Ready.
	ClusterPhaseFailed = "Failed"
)

// DefaultClusterReadyAfter is how many GetCluster reads a new cluster takes
// to become Ready unless SetClusterReadyAfter changes it.
const DefaultClusterReadyAfter = 2

// DefaultClusterTeardownAfter is how many GetCluster reads a deleted cluster
// is still found by unless SetClusterTeardownAfter changes it.
const DefaultClusterTeardownAfter = 2

const (
	// displayNameAnnotation holds the name set at create or with rename.
	displayNameAnnotation = "hyperbolic.ai/display-name"
	// clusterNamespace is the fake account's namespace: its user id,
	// normalized the way the API derives namespaces.
	clusterNamespace         = "user-hyperbolictest"
	defaultKubernetesVersion = "v1.35.7"
	// The conditions a cluster reports, in the order the API lists them.
	condControlPlaneReady = "ControlPlaneReady"
	condWorkersReady      = "WorkersReady"
	condNodesJoined       = "NodesJoined"
	condAddonsReady       = "AddonsReady"
	condReady             = "Ready"
	condScaleInProgress   = "ScaleInProgress"
)

// dnsLabel is the API's rule for every name in a cluster request.
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// DefaultKubernetesGPUOffers is the set of GPU offers a new Server starts
// with, cheapest first, as the API lists them. Every node is a whole machine
// of 8 GPUs.
func DefaultKubernetesGPUOffers() []hyperbolic.KubernetesGPUOffer {
	return []hyperbolic.KubernetesGPUOffer{
		{
			ID: "rtx-pro-6000-pcie-us-east-4-virtual-machine-ethernet", GPUType: "RTX PRO 6000", CanonicalGPUType: "rtx-6000-pro",
			GPUClass: "rtx-pro-6000-pcie", LegacyGPUClass: hyperbolic.Ptr("rtx-6000-pro"), FormFactor: "pcie", Memory: "96 GB",
			Region: "us-east-4", Machine: hyperbolic.KubernetesGPUOfferMachineVirtualMachine, Connection: "ethernet",
			GpusPerNode: 8, PricePerGPUHour: 1.8, InStock: 16, MaxNodes: nullable.NewNullableWithValue(2),
		},
		{
			ID: "h100-sxm-legacy-ib-us-central-3-virtual-machine-infiniband", GPUType: "H100", CanonicalGPUType: "h100",
			GPUClass: "h100-sxm-legacy-ib", FormFactor: "sxm5", Memory: "80 GB",
			Region: "us-central-3", Machine: hyperbolic.KubernetesGPUOfferMachineVirtualMachine, Connection: "infiniband",
			GpusPerNode: 8, PricePerGPUHour: 2.75, InStock: 32, MaxNodes: nullable.NewNullableWithValue(4),
		},
		{
			ID: "h200-sxm-legacy-us-southeast-1-virtual-machine-ethernet", GPUType: "H200", CanonicalGPUType: "h200",
			GPUClass: "h200-sxm-legacy", FormFactor: "sxm5", Memory: "141 GB",
			Region: "us-southeast-1", Machine: hyperbolic.KubernetesGPUOfferMachineVirtualMachine, Connection: "ethernet",
			GpusPerNode: 8, PricePerGPUHour: 3.99, InStock: 16, MaxNodes: nullable.NewNullNullable[int](),
		},
	}
}

// DefaultKubernetesControlPlaneClasses is the set of control-plane classes a
// new Server starts with: a dedicated control plane, the default, and a
// hosted one. Every cluster launches on the first class, as the API launches
// every cluster on its default class.
func DefaultKubernetesControlPlaneClasses() []hyperbolic.KubernetesControlPlaneClass {
	addOns := func() *[]hyperbolic.KubernetesClusterAddOn {
		return &[]hyperbolic.KubernetesClusterAddOn{
			{Name: "gpu-operator", Version: "v26.3.3", Default: hyperbolic.Ptr(true)},
			{Name: "network-operator", Version: "26.4.1", Default: hyperbolic.Ptr(true)},
		}
	}
	dedicated := hyperbolic.KubernetesControlPlaneClass{Spec: hyperbolic.KubernetesControlPlaneClassSpec{
		Provider: "aws",
		Machine:  &hyperbolic.KubernetesClusterMachineShape{CPU: 2, MemoryGiB: 8, DiskGiB: 80},
		AddOns:   addOns(),
	}}
	dedicated.Metadata.Name = "aws-dedicated"
	hosted := hyperbolic.KubernetesControlPlaneClass{Spec: hyperbolic.KubernetesControlPlaneClassSpec{
		Provider: "kamaji",
		AddOns:   addOns(),
	}}
	hosted.Metadata.Name = "kamaji-hosted"
	hosted.Spec.KubernetesVersions = &struct {
		Default         *string   `json:"default,omitempty"`
		SupportedMinors *[]string `json:"supportedMinors,omitempty"`
	}{Default: hyperbolic.Ptr(defaultKubernetesVersion), SupportedMinors: &[]string{"1.35"}}
	return []hyperbolic.KubernetesControlPlaneClass{dedicated, hosted}
}

// kubeState is the fake's managed Kubernetes state, guarded by Server.mu.
type kubeState struct {
	offers  []hyperbolic.KubernetesGPUOffer
	classes []hyperbolic.KubernetesControlPlaneClass
	// clusters holds the clusters not yet gone, by name, and order their
	// names oldest first.
	clusters map[string]*kubeCluster
	order    []string
	// requests holds every launch by requestId, including clusters that are
	// gone, so a replayed create keeps answering as the API does.
	requests      map[string]*kubeCluster
	nextID        int64
	readyAfter    int
	teardownAfter int
	// withoutSSO names the control-plane classes that have no SSO. The API
	// hands out no kubeconfig for their clusters (412 PRECONDITION_FAILED):
	// their only credential is the cluster's admin.conf, which stays internal.
	// The public class schema does not say which classes these are.
	withoutSSO map[string]bool
}

func newKubeState() kubeState {
	return kubeState{
		offers:        DefaultKubernetesGPUOffers(),
		classes:       DefaultKubernetesControlPlaneClasses(),
		clusters:      map[string]*kubeCluster{},
		requests:      map[string]*kubeCluster{},
		nextID:        1000,
		readyAfter:    DefaultClusterReadyAfter,
		teardownAfter: DefaultClusterTeardownAfter,
		withoutSSO:    map[string]bool{"kamaji-hosted": true},
	}
}

// kubeCluster is one cluster. Its API objects are built from it on every
// read, so they never share memory with the state or each other.
type kubeCluster struct {
	name      string
	request   []byte // the create body with defaults applied, to tell replays apart
	createdAt time.Time

	displayName string
	classRef    string
	cpMachine   *hyperbolic.KubernetesClusterMachineShape
	hosted      bool // a hosted control plane has no control-plane nodes
	version     string
	localDisk   string
	addOns      []string // nil means the class defaults
	pool        hyperbolic.KubernetesClusterNodePoolSpec
	generation  int

	phase string
	// readyAfter is how many GetCluster reads take the cluster to Running,
	// and reads how many it has had. Zero readyAfter means it moves only
	// with SetClusterPhase.
	readyAfter int
	reads      int
	cpReadyAt  time.Time
	readyAt    time.Time
	// started is set once the cluster has been Running. Only then can its
	// node group be scaled.
	started bool
	// settled is the node count the pool last finished a change at. A
	// change settles on the next GetCluster read.
	settled  int
	scaledAt time.Time
	// noCapacity holds a scale-up waiting for GPU capacity: it does not
	// settle, and it reads as blocked until withdrawn or capacity returns.
	noCapacity bool

	deletedAt     time.Time
	teardownAfter int
	deleteReads   int
}

// SetClusterReadyAfter sets how many GetCluster reads a cluster created
// afterwards takes to become Ready. Its control plane comes up, with an
// endpoint and a kubeconfig, one read before that. Zero leaves new clusters
// Pending until SetClusterPhase moves them. The default is
// DefaultClusterReadyAfter. Listing clusters does not count as a read.
func (s *Server) SetClusterReadyAfter(reads int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kube.readyAfter = max(0, reads)
}

// SetClusterTeardownAfter sets how many GetCluster reads a cluster deleted
// afterwards is still found by. Until then it reads as terminating, with
// metadata.deletionTimestamp set, and on that read it is gone and answers 404.
// Zero keeps deleted clusters until FinishClusterDeletion. The default is
// DefaultClusterTeardownAfter.
func (s *Server) SetClusterTeardownAfter(reads int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kube.teardownAfter = max(0, reads)
}

// SetClusterPhase moves a cluster to phase, one of the ClusterPhase
// constants, and stops it moving on its own. Running sets the Ready
// condition and lets its node group be scaled. It reports whether the
// cluster exists and the phase is one the fake models.
func (s *Server) SetClusterPhase(name, phase string) bool {
	switch phase {
	case ClusterPhasePending, ClusterPhaseProvisioning, ClusterPhaseProvisioningWorkers, ClusterPhaseRunning, ClusterPhaseFailed:
	default:
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.kube.clusters[name]
	if !ok {
		return false
	}
	c.readyAfter = 0
	c.setPhase(phase, time.Now().UTC().Truncate(time.Second))
	return true
}

// SetClusterCapacity sets whether a cluster's node group can find GPU
// capacity. Without it, a scale-up does not settle and its scale state reads
// blocked (InsufficientCapacity), which is the only increase the API lets a
// caller withdraw with cancel. Restoring capacity lets a waiting increase
// settle on the next GetCluster read. It reports whether the cluster exists.
func (s *Server) SetClusterCapacity(name string, available bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.kube.clusters[name]
	if !ok {
		return false
	}
	c.noCapacity = !available
	return true
}

// FinishClusterDeletion ends a deleted cluster's teardown, so it is gone
// from then on. It reports whether a deleted cluster was found.
func (s *Server) FinishClusterDeletion(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.kube.clusters[name]
	if !ok || c.deletedAt.IsZero() {
		return false
	}
	s.kube.removeLocked(name)
	return true
}

// Clusters returns the clusters that are not gone, terminating ones
// included, oldest first. Reading them does not move them along.
func (s *Server) Clusters() []hyperbolic.KubernetesClusterWithOwner {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]hyperbolic.KubernetesClusterWithOwner, 0, len(s.kube.order))
	for _, name := range s.kube.order {
		out = append(out, s.kube.clusters[name].withOwner())
	}
	return out
}

// SetKubernetesGPUOffers replaces the GPU offers. Creates and scale-ups are
// priced against them.
func (s *Server) SetKubernetesGPUOffers(offers ...hyperbolic.KubernetesGPUOffer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kube.offers = append([]hyperbolic.KubernetesGPUOffer(nil), offers...)
}

// SetKubernetesClassesWithoutSSO replaces the set of control-plane classes
// that have no SSO. Kubeconfig answers 412 PRECONDITION_FAILED for a cluster
// of such a class, as the API does. By default the set is "kamaji-hosted",
// matching staging.
func (s *Server) SetKubernetesClassesWithoutSSO(names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kube.withoutSSO = map[string]bool{}
	for _, n := range names {
		s.kube.withoutSSO[n] = true
	}
}

// SetKubernetesControlPlaneClasses replaces the control-plane classes. The
// first is the default: every cluster created afterwards launches on it.
func (s *Server) SetKubernetesControlPlaneClasses(classes ...hyperbolic.KubernetesControlPlaneClass) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kube.classes = append([]hyperbolic.KubernetesControlPlaneClass(nil), classes...)
}

func (k *kubeState) removeLocked(name string) {
	delete(k.clusters, name)
	k.order = slices.DeleteFunc(k.order, func(n string) bool { return n == name })
}

// defaultClassLocked is the class every cluster launches on: the first one.
// The API takes no class on create.
func (k *kubeState) defaultClassLocked() (hyperbolic.KubernetesControlPlaneClass, bool) {
	if len(k.classes) == 0 {
		return hyperbolic.KubernetesControlPlaneClass{}, false
	}
	return k.classes[0], true
}

// offerLocked prices a pool as the API does: the cheapest offer of its GPU
// class with its GPUs per node, in its region when it names one. An existing
// pool also matches an offer's legacy class name.
func (k *kubeState) offerLocked(class string, gpus int, region *string, existingPool bool) (hyperbolic.KubernetesGPUOffer, bool) {
	var best *hyperbolic.KubernetesGPUOffer
	for i, o := range k.offers {
		classMatches := o.GPUClass == class || (existingPool && o.LegacyGPUClass != nil && *o.LegacyGPUClass == class)
		if !classMatches || o.GpusPerNode != gpus || (region != nil && o.Region != *region) {
			continue
		}
		if best == nil || o.PricePerGPUHour < best.PricePerGPUHour {
			best = &k.offers[i]
		}
	}
	if best == nil {
		return hyperbolic.KubernetesGPUOffer{}, false
	}
	return *best, true
}

// costPerHourCents is what nodes of an offer cost, rounded to whole cents as
// the API bills them.
func costPerHourCents(o hyperbolic.KubernetesGPUOffer, gpusPerNode, nodes int) float64 {
	return math.Round(o.PricePerGPUHour * 100 * float64(gpusPerNode*nodes))
}

// setPhase moves the cluster to phase, stamping the condition transitions it
// passes.
func (c *kubeCluster) setPhase(phase string, now time.Time) {
	c.phase = phase
	switch phase {
	case ClusterPhaseProvisioningWorkers:
		if c.cpReadyAt.IsZero() {
			c.cpReadyAt = now
		}
	case ClusterPhaseRunning:
		if c.cpReadyAt.IsZero() {
			c.cpReadyAt = now
		}
		if c.readyAt.IsZero() {
			c.readyAt = now
		}
		c.started = true
	}
}

// observe is one GetCluster read: a pool change settles, and the bring-up
// moves on.
func (c *kubeCluster) observe(now time.Time) {
	c.reads++
	if !c.blocked() {
		c.settled = c.pool.NodeCount
	}
	if c.readyAfter == 0 {
		return
	}
	switch {
	case c.reads >= c.readyAfter:
		c.setPhase(ClusterPhaseRunning, now)
	case c.reads >= c.readyAfter-1:
		c.setPhase(ClusterPhaseProvisioningWorkers, now)
	default:
		c.setPhase(ClusterPhaseProvisioning, now)
	}
}

func (c *kubeCluster) controlPlaneUp() bool {
	return c.phase == ClusterPhaseProvisioningWorkers || c.phase == ClusterPhaseRunning
}

func (c *kubeCluster) terminating() bool { return !c.deletedAt.IsZero() }

// scaling reports a node-group change in flight on a running cluster.
func (c *kubeCluster) scaling() bool {
	return c.phase == ClusterPhaseRunning && c.settled != c.pool.NodeCount
}

// scalingUp reports nodes joining a running cluster, which holds its Ready
// condition False until they have.
func (c *kubeCluster) scalingUp() bool { return c.scaling() && c.pool.NodeCount > c.settled }

// blocked reports a scale-up waiting for GPU capacity.
func (c *kubeCluster) blocked() bool { return c.noCapacity && c.scalingUp() }

// capacityReason is the blockedReason a scale-up waiting for capacity reads.
const capacityReason = "InsufficientCapacity"

func (c *kubeCluster) endpoint() string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(clusterNamespace + "/" + c.name))
	return fmt.Sprintf("%016x.controlplanes.hyperbolictest.example:6443", h.Sum64())
}

func (c *kubeCluster) cpReplicas() int { return 3 }

func (c *kubeCluster) metadata() hyperbolic.KubernetesClusterMetadata {
	created := c.createdAt
	m := hyperbolic.KubernetesClusterMetadata{
		Name:              c.name,
		Namespace:         hyperbolic.Ptr(clusterNamespace),
		Generation:        hyperbolic.Ptr(c.generation),
		CreationTimestamp: &created,
	}
	if c.displayName != "" {
		m.Annotations = &map[string]string{displayNameAnnotation: c.displayName}
	}
	if c.terminating() {
		deleted := c.deletedAt
		m.DeletionTimestamp = &deleted
	}
	return m
}

func (c *kubeCluster) spec() hyperbolic.KubernetesClusterSpec {
	pool := c.pool
	pool.Region = hyperbolic.Ptr(*c.pool.Region)
	s := hyperbolic.KubernetesClusterSpec{
		KubernetesVersion: hyperbolic.Ptr(c.version),
		ControlPlane: hyperbolic.KubernetesClusterControlPlaneSpec{
			ClassRef: c.classRef,
			Replicas: hyperbolic.Ptr(c.cpReplicas()),
		},
		Pools: &[]hyperbolic.KubernetesClusterNodePoolSpec{pool},
		Cni: &struct {
			Name string `json:"name"`
		}{Name: "flannel"},
		Storage: &struct {
			LocalDisk string `json:"localDisk"`
		}{LocalDisk: c.localDisk},
	}
	if c.cpMachine != nil {
		m := *c.cpMachine
		s.ControlPlane.Machine = &m
	}
	if c.addOns != nil {
		addOns := slices.Clone(c.addOns)
		s.AddOns = &addOns
	}
	return s
}

// status is what the cluster reports in its phase, the way the API's
// controller reports it.
func (c *kubeCluster) status() *hyperbolic.KubernetesClusterStatus {
	nodes := c.pool.NodeCount
	running, failed, cpUp := c.phase == ClusterPhaseRunning, c.phase == ClusterPhaseFailed, c.controlPlaneUp()
	scalingUp := c.scalingUp()

	cond := func(typ string, ok bool, reason, message string, at time.Time, pendingReason, pendingMessage string) hyperbolic.KubernetesClusterCondition {
		if !ok {
			reason, message, at = pendingReason, pendingMessage, c.createdAt
		}
		status := "False"
		if ok {
			status = "True"
		}
		return hyperbolic.KubernetesClusterCondition{
			Type: typ, Status: status, Reason: reason, Message: message,
			LastTransitionTime: at, ObservedGeneration: hyperbolic.Ptr(c.generation),
		}
	}
	var message string
	switch c.phase {
	case ClusterPhasePending:
		message = "admitting cluster"
	case ClusterPhaseProvisioning:
		message = "provisioning control plane"
	case ClusterPhaseProvisioningWorkers:
		message = fmt.Sprintf("waiting on %d worker node(s)", nodes)
	case ClusterPhaseRunning:
		message = "cluster ready"
	case ClusterPhaseFailed:
		message = "bring-up failed"
	}
	pendingReason := "Provisioning"
	if failed {
		pendingReason = "Failed"
	}
	conditions := []hyperbolic.KubernetesClusterCondition{
		cond(condControlPlaneReady, cpUp, "Ready", "control plane ready at "+c.endpoint(), c.cpReadyAt, pendingReason, "waiting for the hosted apiserver to accept traffic"),
		cond(condWorkersReady, running && !scalingUp, "Ready", fmt.Sprintf("all %d worker node(s) running with SSH", nodes), c.readyAt, "Provisioning", fmt.Sprintf("0/%d worker node(s) running with SSH", nodes)),
		cond(condNodesJoined, running, "Joined", "all worker nodes joined the control plane", c.readyAt, "Pending", "waiting for worker nodes to join"),
		cond(condAddonsReady, running, "Ready", fmt.Sprintf("CNI + %d addon(s) applied", max(len(c.addOns), 2)), c.readyAt, "Pending", "waiting to apply the CNI and addons"),
		cond(condReady, running && !scalingUp, "Running", "control plane, workers, join and addons all ready", c.readyAt, pendingReason, message),
	}
	if scalingUp {
		conditions[1].Reason, conditions[1].Message = "WorkerNotReady", fmt.Sprintf("%d worker(s) not ready", nodes-c.settled)
		conditions[4].Reason, conditions[4].Message = "WorkersNotReady", "workers are joining"
	}
	if c.scaling() {
		conditions = append(conditions, hyperbolic.KubernetesClusterCondition{
			Type: condScaleInProgress, Status: "True", Reason: "Scaling", Message: "node pool change in progress", LastTransitionTime: c.scaledAt,
		})
	}

	readyWorkers, available := 0, 0
	if running {
		readyWorkers, available = min(nodes, c.settled), min(nodes, c.settled)
		if !c.scaling() {
			readyWorkers, available = nodes, nodes
		}
	}
	readyCP := 0
	if cpUp && !c.hosted {
		readyCP = c.cpReplicas()
	}
	pool := hyperbolic.KubernetesClusterNodePoolStatus{Name: c.pool.Name, Region: hyperbolic.Ptr(*c.pool.Region)}
	if c.phase != ClusterPhasePending {
		pool.DesiredNodes = hyperbolic.Ptr(nodes)
		pool.CurrentNodes = hyperbolic.Ptr(max(nodes, c.settled))
		pool.AvailableNodes = hyperbolic.Ptr(available)
		pool.SettledNodes = hyperbolic.Ptr(c.settled)
	}
	if c.blocked() {
		pool.BlockedReason = hyperbolic.Ptr(capacityReason)
	}
	st := &hyperbolic.KubernetesClusterStatus{
		ObservedGeneration: hyperbolic.Ptr(c.generation),
		Phase:              hyperbolic.Ptr(c.phase),
		Message:            hyperbolic.Ptr(message),
		Conditions:         &conditions,
		ReadyWorkers:       hyperbolic.Ptr(fmt.Sprintf("%d/%d", readyWorkers, nodes)),
		ReadyControlPlane:  hyperbolic.Ptr(fmt.Sprintf("%d/%d", readyCP, c.cpReplicas())),
		Pools:              &[]hyperbolic.KubernetesClusterNodePoolStatus{pool},
	}
	if c.phase != ClusterPhasePending {
		st.KubernetesVersion = hyperbolic.Ptr(c.version)
	}
	if cpUp {
		st.ControlPlaneEndpoint = hyperbolic.Ptr(c.endpoint())
		st.CertificateAuthorityData = hyperbolic.Ptr(base64.StdEncoding.EncodeToString([]byte("hyperbolictest CA, not a real certificate")))
	}
	return st
}

func (c *kubeCluster) object() hyperbolic.KubernetesCluster {
	return hyperbolic.KubernetesCluster{Metadata: c.metadata(), Spec: c.spec(), Status: c.status()}
}

func (c *kubeCluster) withOwner() hyperbolic.KubernetesClusterWithOwner {
	return hyperbolic.KubernetesClusterWithOwner{
		Metadata: c.metadata(), Spec: c.spec(), Status: c.status(),
		Owner: nullable.NewNullableWithValue(hyperbolic.KubernetesClusterOwner{UserID: "user_hyperbolictest", OrgID: nullable.NewNullNullable[string]()}),
	}
}

// summary is the cluster as the list reports it.
func (c *kubeCluster) summary() hyperbolic.KubernetesClusterSummary {
	st := c.status()
	ready := c.phase == ClusterPhaseRunning && !c.scalingUp()
	scaling := c.scaling() && !c.terminating()
	nodes := c.pool.NodeCount
	sum := hyperbolic.KubernetesClusterSummary{
		Name:                 c.name,
		Namespace:            clusterNamespace,
		Phase:                st.Phase,
		Ready:                ready,
		Terminating:          c.terminating(),
		Endpoint:             st.ControlPlaneEndpoint,
		KubernetesVersion:    hyperbolic.Ptr(c.version),
		ControlPlaneClass:    c.classRef,
		ControlPlaneReplicas: c.cpReplicas(),
		Scaling:              scaling,
		Operational:          ready || scaling,
		Workers:              nullable.NewNullableWithValue(readyCount(*st.ReadyWorkers)),
		ControlPlaneNodes:    nullable.NewNullableWithValue(readyCount(*st.ReadyControlPlane)),
		DesiredWorkerNodes:   nodes,
		DesiredGPUCount:      nodes * c.pool.GPU.Count,
		Pools: []hyperbolic.KubernetesClusterSummaryNodePool{{
			Name: c.pool.Name, GPUClass: c.pool.GPU.Class, GPUCount: c.pool.GPU.Count, NodeCount: nodes,
			Region: hyperbolic.Ptr(*c.pool.Region), Scale: c.scaleState(),
		}},
	}
	if c.displayName != "" {
		sum.DisplayName = hyperbolic.Ptr(c.displayName)
	}
	return sum
}

// scaleState is the pool's node-count change, null before the pool is placed.
func (c *kubeCluster) scaleState() nullable.Nullable[hyperbolic.KubernetesNodePoolScaleState] {
	var state hyperbolic.KubernetesNodePoolScaleState
	var err error
	to := c.pool.NodeCount
	switch {
	case c.phase == ClusterPhasePending:
		return nullable.NewNullNullable[hyperbolic.KubernetesNodePoolScaleState]()
	case c.blocked():
		err = state.FromNodePoolScaleBlocked(hyperbolic.NodePoolScaleBlocked{Kind: hyperbolic.NodePoolScaleBlockedKindBlocked, From: c.settled, To: to, Reason: capacityReason, Capacity: true})
	case c.scalingUp():
		err = state.FromNodePoolScalingUp(hyperbolic.NodePoolScalingUp{Kind: hyperbolic.NodePoolScalingUpKindScalingUp, From: c.settled, To: to, Available: c.settled, Joining: to - c.settled})
	case c.scaling():
		err = state.FromNodePoolScalingDown(hyperbolic.NodePoolScalingDown{Kind: hyperbolic.NodePoolScalingDownKindScalingDown, From: c.settled, To: to})
	default:
		err = state.FromNodePoolScaleSettled(hyperbolic.NodePoolScaleSettled{Kind: hyperbolic.NodePoolScaleSettledKindSettled, Nodes: to})
	}
	if err != nil {
		panic(fmt.Sprintf("hyperbolictest: encode scale state: %v", err))
	}
	return nullable.NewNullableWithValue(state)
}

// readyCount parses a "<ready>/<desired>" counter the fake wrote.
func readyCount(s string) hyperbolic.KubernetesClusterNodeCounts {
	var n hyperbolic.KubernetesClusterNodeCounts
	_, _ = fmt.Sscanf(s, "%d/%d", &n.Ready, &n.Desired)
	return n
}

// kubeconfig is a per-cluster sign-in kubeconfig shaped like the API's for a
// class with single sign-on. It points at a host that does not resolve.
func (c *kubeCluster) kubeconfig() string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: %[1]s
clusters:
  - name: %[1]s
    cluster:
      server: https://%[2]s
      certificate-authority-data: %[3]s
contexts:
  - name: %[1]s
    context:
      cluster: %[1]s
      user: hyperbolic-sso
users:
  - name: hyperbolic-sso
    user:
      exec:
        apiVersion: client.authentication.k8s.io/v1beta1
        command: kubectl
        args:
          - oidc-login
          - get-token
          - --oidc-issuer-url=https://oidc.hyperbolictest.example
          - --oidc-client-id=hyperbolic-gkc:%[4]s/%[1]s
          - --oidc-pkce-method=S256
          - --listen-address=127.0.0.1:0
        interactiveMode: IfAvailable
`, c.name, c.endpoint(), *c.status().CertificateAuthorityData, clusterNamespace)
}

// validName checks a name against the API's DNS label rule.
func validName(w http.ResponseWriter, field, name string) bool {
	if len(name) == 0 || len(name) > 63 || !dnsLabel.MatchString(name) {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST",
			field+": lowercase alphanumerics and hyphens, at most 63; must start and end alphanumeric")
		return false
	}
	return true
}

func writeClusterNotFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, hyperbolic.CodeNotFound, "Not found")
}

// decodeBody decodes a request body, answering 400 when it can't.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return false
	}
	return true
}

func (a *api) ListKubernetesGPUOffers(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(w, r) {
		return
	}
	a.s.mu.Lock()
	offers := slices.Clone(a.s.kube.offers)
	a.s.mu.Unlock()
	// Cheapest first, as the API lists them.
	slices.SortStableFunc(offers, func(x, y hyperbolic.KubernetesGPUOffer) int {
		return cmp.Compare(x.PricePerGPUHour, y.PricePerGPUHour)
	})
	writeJSON(w, http.StatusOK, offers)
}

func (a *api) ListKubernetesControlPlaneClasses(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(w, r) {
		return
	}
	a.s.mu.Lock()
	classes := slices.Clone(a.s.kube.classes)
	a.s.mu.Unlock()
	writeJSON(w, http.StatusOK, classes)
}

// ListKubernetesClusters lists the clusters not gone yet, terminating ones
// included, oldest first. It does not move them along.
func (a *api) ListKubernetesClusters(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(w, r) {
		return
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	out := make([]hyperbolic.KubernetesClusterSummary, 0, len(a.s.kube.order))
	for _, name := range a.s.kube.order {
		out = append(out, a.s.kube.clusters[name].summary())
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateKubernetesCluster launches a cluster the way the API does: the
// request is keyed by requestId before anything else is checked, so a replay
// with the same body answers with the same cluster and one with another body
// is a 409 CONFLICT. A new launch goes on the default (first) control-plane
// class, is checked against it, the GPU offers and the balance, and answers
// Pending.
func (a *api) CreateKubernetesCluster(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(w, r) {
		return
	}
	var body bytes.Buffer
	if _, err := body.ReadFrom(r.Body); err != nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	var req hyperbolic.CreateKubernetesClusterParams
	var present struct {
		RequestID *string `json:"requestId"`
	}
	if err := json.Unmarshal(body.Bytes(), &req); err != nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
		return
	}
	if err := json.Unmarshal(body.Bytes(), &present); err != nil || present.RequestID == nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "requestId: a UUID is required")
		return
	}
	if !validateCreate(w, &req) {
		return
	}
	// The body with defaults applied, unknown fields dropped, is what a
	// replay must match.
	canonical, err := json.Marshal(req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", err.Error())
		return
	}

	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	k := &a.s.kube
	if prev, ok := k.requests[req.RequestID.String()]; ok {
		switch {
		case !bytes.Equal(prev.request, canonical):
			writeError(w, http.StatusConflict, "CONFLICT", "This launch id was already used for a different cluster. Start a new launch.")
		case prev.terminating():
			writeError(w, http.StatusConflict, "CONFLICT", "This launch was cancelled. Start a new one.")
		default:
			writeJSON(w, http.StatusOK, prev.object())
		}
		return
	}

	class, ok := k.defaultClassLocked()
	if !ok {
		writeError(w, http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", "No default control-plane class.")
		return
	}
	if msg := kubernetesVersionProblem(req.KubernetesVersion, class); msg != "" {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", msg)
		return
	}
	offer, ok := k.offerLocked(req.Pool.GPU.Class, req.Pool.GPU.Count, req.Pool.Region, false)
	if !ok {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "That GPU configuration is not available right now. Pick another from the catalog.")
		return
	}
	if a.s.balance.BalanceCents+a.s.balance.MaxOverdraftCents < costPerHourCents(offer, req.Pool.GPU.Count, req.Pool.NodeCount) {
		writeError(w, http.StatusBadRequest, hyperbolic.CodeInsufficientBalance, "balance does not cover one hour")
		return
	}

	now := time.Now().UTC().Truncate(time.Second)
	c := &kubeCluster{
		name:          fmt.Sprintf("fake-cluster-%d", k.nextID),
		request:       canonical,
		createdAt:     now,
		displayName:   req.Name,
		classRef:      class.Metadata.Name,
		cpMachine:     class.Spec.Machine,
		hosted:        class.Spec.Provider == "kamaji",
		version:       defaultKubernetesVersion,
		localDisk:     "none",
		generation:    1,
		phase:         ClusterPhasePending,
		readyAfter:    k.readyAfter,
		teardownAfter: k.teardownAfter,
		pool: hyperbolic.KubernetesClusterNodePoolSpec{
			Name:      fmt.Sprintf("fake-pool-%d", k.nextID+1),
			NodeCount: req.Pool.NodeCount,
			GPU:       hyperbolic.KubernetesClusterNodePoolGPU{Class: req.Pool.GPU.Class, Count: req.Pool.GPU.Count},
			// The quoted region is pinned, so the pool is placed where it
			// was priced.
			Region: hyperbolic.Ptr(offer.Region),
		},
		settled: req.Pool.NodeCount,
	}
	k.nextID += 2
	if class.Spec.KubernetesVersions != nil && class.Spec.KubernetesVersions.Default != nil {
		c.version = *class.Spec.KubernetesVersions.Default
	}
	if req.KubernetesVersion != nil {
		c.version = *req.KubernetesVersion
	}
	if req.LocalDisk != nil {
		c.localDisk = string(*req.LocalDisk)
	}
	if req.AddOns != nil && len(*req.AddOns) > 0 {
		c.addOns = slices.Clone(*req.AddOns)
	}
	k.clusters[c.name] = c
	k.order = append(k.order, c.name)
	k.requests[req.RequestID.String()] = c
	writeJSON(w, http.StatusOK, c.object())
}

// validateCreate checks a create body the way the API's schema does, and
// applies its defaults.
func validateCreate(w http.ResponseWriter, req *hyperbolic.CreateKubernetesClusterParams) bool {
	if !validName(w, "name", req.Name) || !validName(w, "pool.name", req.Pool.Name) {
		return false
	}
	bad := func(msg string) bool {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", msg)
		return false
	}
	switch {
	case req.Pool.NodeCount < 1 || req.Pool.NodeCount > 64:
		return bad("pool.nodeCount must be between 1 and 64")
	case req.Pool.GPU.Class == "":
		return bad("pool.gpu.class is required")
	case req.Pool.GPU.Count < 1 || req.Pool.GPU.Count > 8:
		return bad("pool.gpu.count must be between 1 and 8")
	case req.ControlPlaneReplicas != nil && *req.ControlPlaneReplicas != hyperbolic.CreateKubernetesClusterParamsControlPlaneReplicasN3:
		return bad("controlPlaneReplicas must be 3")
	case req.LocalDisk != nil && !req.LocalDisk.Valid():
		return bad("localDisk must be none, ephemeral or topolvm")
	case req.UsageIntent != nil && !req.UsageIntent.Valid():
		return bad("usageIntent must be training, finetune, inference, notebook or custom")
	}
	if req.ControlPlaneReplicas == nil {
		req.ControlPlaneReplicas = hyperbolic.Ptr(hyperbolic.CreateKubernetesClusterParamsControlPlaneReplicasN3)
	}
	return true
}

// GetKubernetesCluster reads a cluster, which is what moves it along: its
// bring-up advances, a node-group change settles, and a deleted cluster's
// teardown finishes after SetClusterTeardownAfter reads.
func (a *api) GetKubernetesCluster(w http.ResponseWriter, r *http.Request, params hyperbolic.GetKubernetesClusterParams) {
	if !a.authorized(w, r) || !validName(w, "name", params.Name) {
		return
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	c, ok := a.s.kube.clusters[params.Name]
	if !ok {
		writeClusterNotFound(w)
		return
	}
	if c.terminating() {
		c.deleteReads++
		if c.teardownAfter > 0 && c.deleteReads >= c.teardownAfter {
			a.s.kube.removeLocked(c.name)
			writeClusterNotFound(w)
			return
		}
	} else {
		c.observe(time.Now().UTC().Truncate(time.Second))
	}
	writeJSON(w, http.StatusOK, c.withOwner())
}

// GetKubernetesKubeconfig answers with a kubeconfig once the control plane
// is up, and with a null one before.
func (a *api) GetKubernetesKubeconfig(w http.ResponseWriter, r *http.Request, params hyperbolic.GetKubernetesKubeconfigParams) {
	if !a.authorized(w, r) || !validName(w, "name", params.Name) {
		return
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	c, ok := a.s.kube.clusters[params.Name]
	if !ok {
		writeClusterNotFound(w)
		return
	}
	if a.s.kube.withoutSSO[c.classRef] {
		writeError(w, http.StatusPreconditionFailed, hyperbolic.CodePreconditionFailed,
			fmt.Sprintf("Control-plane class %q has no SSO, so it has no downloadable kubeconfig", c.classRef))
		return
	}
	out := hyperbolic.KubernetesClusterKubeconfig{Kubeconfig: nullable.NewNullNullable[string]()}
	if c.controlPlaneUp() {
		out.Kubeconfig = nullable.NewNullableWithValue(c.kubeconfig())
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteKubernetesCluster marks a cluster terminating. Deleting it again
// while it is succeeds again.
func (a *api) DeleteKubernetesCluster(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(w, r) {
		return
	}
	var req hyperbolic.DeleteKubernetesClusterParams
	if !decodeBody(w, r, &req) || !validName(w, "name", req.Name) {
		return
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	c, ok := a.s.kube.clusters[req.Name]
	if !ok {
		writeClusterNotFound(w)
		return
	}
	if !c.terminating() {
		c.deletedAt = time.Now().UTC().Truncate(time.Second)
	}
	writeJSON(w, http.StatusOK, hyperbolic.DeleteKubernetesClusterResponse{CleanupPending: false})
}

// RenameKubernetesCluster sets the display name annotation. An empty name
// clears it. The cluster's identifier never changes.
func (a *api) RenameKubernetesCluster(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(w, r) {
		return
	}
	var req hyperbolic.RenameKubernetesClusterParams
	if !decodeBody(w, r, &req) || !validName(w, "name", req.Name) {
		return
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if len(displayName) > 63 {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "displayName: at most 63 characters")
		return
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	c, ok := a.s.kube.clusters[req.Name]
	if !ok {
		writeClusterNotFound(w)
		return
	}
	c.displayName = displayName
	writeJSON(w, http.StatusOK, c.object())
}

// ScaleKubernetesNodePool changes the node group's size, with the API's
// checks in its order: the group must exist, be at nodeCount or
// expectedNodeCount (else 409 CONFLICT, "The rental changed"), a cancel must
// withdraw a scale-up waiting for capacity to a lower count (else 409
// CONFLICT, so a retried cancel fails), and the cluster must have been
// Running and not be terminating (else 400). A scale-up is refused with 409
// CONFLICT while an earlier one has not settled, and is priced against the
// GPU offers and the balance. The change settles on the next GetCluster read
// unless it waits for capacity (see SetClusterCapacity).
func (a *api) ScaleKubernetesNodePool(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(w, r) {
		return
	}
	var req hyperbolic.ScaleKubernetesNodePoolParams
	if !decodeBody(w, r, &req) || !validName(w, "name", req.Name) || !validName(w, "poolName", req.PoolName) {
		return
	}
	if req.NodeCount < 1 || req.NodeCount > 64 {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "nodeCount must be between 1 and 64")
		return
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	c, ok := a.s.kube.clusters[req.Name]
	if !ok {
		writeClusterNotFound(w)
		return
	}
	if c.pool.Name != req.PoolName {
		writeError(w, http.StatusNotFound, hyperbolic.CodeNotFound, "No such node group on this cluster.")
		return
	}
	current := c.pool.NodeCount
	if current != req.NodeCount && current != req.ExpectedNodeCount {
		writeError(w, http.StatusConflict, hyperbolic.CodeConflict, "The rental changed. Try again.")
		return
	}
	// Only a blocked, unchanged scale-up can be taken back.
	withdrawable := c.blocked() && req.NodeCount < current
	if req.Cancel != nil && *req.Cancel && !withdrawable {
		writeError(w, http.StatusConflict, hyperbolic.CodeConflict, "The rental changed. Try again.")
		return
	}
	if !c.started || c.terminating() {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "This node group can be scaled once the cluster is running.")
		return
	}
	if req.NodeCount == current {
		writeJSON(w, http.StatusOK, scaleResponse(c, false))
		return
	}
	if req.NodeCount > current {
		if current > c.settled {
			writeError(w, http.StatusConflict, "CONFLICT", "This node group is still adding nodes. Wait for them to join, or remove nodes, before adding more.")
			return
		}
		offer, ok := a.s.kube.offerLocked(c.pool.GPU.Class, c.pool.GPU.Count, c.pool.Region, true)
		if !ok {
			writeError(w, http.StatusBadRequest, "BAD_REQUEST", "That GPU configuration is not available right now, so the group can't grow.")
			return
		}
		if a.s.balance.BalanceCents+a.s.balance.MaxOverdraftCents < costPerHourCents(offer, c.pool.GPU.Count, req.NodeCount-current) {
			writeError(w, http.StatusBadRequest, hyperbolic.CodeInsufficientBalance, "balance does not cover one hour")
			return
		}
	}
	c.pool.NodeCount = req.NodeCount
	c.generation++
	c.scaledAt = time.Now().UTC().Truncate(time.Second)
	writeJSON(w, http.StatusOK, scaleResponse(c, true))
}

func scaleResponse(c *kubeCluster, resized bool) hyperbolic.ScaleKubernetesNodePoolResponse {
	return hyperbolic.ScaleKubernetesNodePoolResponse{Metadata: c.metadata(), Spec: c.spec(), Status: c.status(), Resized: resized}
}

var kubernetesVersionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)(?:\.\d+)?$`)

// kubernetesVersionProblem mirrors the API's create-time check: a version must
// be well formed, and its minor listed in the class's supportedMinors when the
// class lists any. It returns the API's message, or "" when the version is
// acceptable or absent.
func kubernetesVersionProblem(version *string, class hyperbolic.KubernetesControlPlaneClass) string {
	if version == nil {
		return ""
	}
	m := kubernetesVersionPattern.FindStringSubmatch(*version)
	if m == nil {
		return fmt.Sprintf("%q is not a Kubernetes version. Use the form v1.35.12, or omit it for the class default.", *version)
	}
	kv := class.Spec.KubernetesVersions
	if kv == nil || kv.SupportedMinors == nil || len(*kv.SupportedMinors) == 0 {
		return ""
	}
	minor := m[1] + "." + m[2]
	if slices.Contains(*kv.SupportedMinors, minor) {
		return ""
	}
	return fmt.Sprintf("Control-plane class %q does not support Kubernetes %s. Supported: %s.",
		class.Metadata.Name, minor, strings.Join(*kv.SupportedMinors, ", "))
}
