package controller

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	metav1apply "k8s.io/client-go/applyconfigurations/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	ofenv1 "github.com/cybozu-go/ofen/api/v1"
	ofenv1apply "github.com/cybozu-go/ofen/internal/applyconfigurations/api/v1"
	"github.com/cybozu-go/ofen/internal/constants"
	"github.com/cybozu-go/ofen/internal/metrics"
	"github.com/cybozu-go/ofen/internal/util"
)

// ImagePrefetchReconciler reconciles a ImagePrefetch object
type ImagePrefetchReconciler struct {
	client.Client
	Scheme                             *runtime.Scheme
	ImagePullNodeLimit                 int
	MaxConcurrentNodeImageSetCreations int
}

// +kubebuilder:rbac:groups=ofen.cybozu.io,resources=imageprefetches,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ofen.cybozu.io,resources=imageprefetches/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=ofen.cybozu.io,resources=imageprefetches/finalizers,verbs=update
// +kubebuilder:rbac:groups=ofen.cybozu.io,resources=nodeimagesets,verbs=get;list;watch;create;update;patch;delete;deletecollection
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch

func (r *ImagePrefetchReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var imgPrefetch ofenv1.ImagePrefetch
	if err := r.Get(ctx, req.NamespacedName, &imgPrefetch); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if imgPrefetch.DeletionTimestamp != nil {
		logger.Info("starting finalization")
		if err := r.finalize(ctx, &imgPrefetch); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to finalize: %w", err)
		}
		logger.Info("finished finalization")

		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(&imgPrefetch, constants.ImagePrefetchFinalizer) {
		controllerutil.AddFinalizer(&imgPrefetch, constants.ImagePrefetchFinalizer)
		err := r.Update(ctx, &imgPrefetch)
		if err != nil {
			logger.Error(err, "failed to add finalizer")
			return ctrl.Result{}, err
		}
		// Adding the finalizer triggers another reconciliation.
		return ctrl.Result{}, nil
	}

	selectNodes, err := r.selectTargetNodes(ctx, &imgPrefetch)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to select target nodes: %w", err)
	}

	sort.Strings(selectNodes)
	err = r.createOrUpdateNodeImageSet(ctx, &imgPrefetch, selectNodes)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create or update NodeImageSet: %w", err)
	}

	return r.updateStatus(ctx, &imgPrefetch, selectNodes)
}

func (r *ImagePrefetchReconciler) finalize(ctx context.Context, imgPrefetch *ofenv1.ImagePrefetch) error {
	logger := log.FromContext(ctx)
	if !controllerutil.ContainsFinalizer(imgPrefetch, constants.ImagePrefetchFinalizer) {
		return nil
	}

	logger.Info("deleting NodeImageSets")
	opts := []client.DeleteAllOfOption{
		client.MatchingLabels{
			constants.OwnerImagePrefetchNamespace: imgPrefetch.Namespace,
			constants.OwnerImagePrefetchName:      imgPrefetch.Name,
		},
	}
	err := r.DeleteAllOf(ctx, &ofenv1.NodeImageSet{}, opts...)
	if err != nil {
		if !errors.IsNotFound(err) {
			return fmt.Errorf("failed to delete NodeImageSets: %w", err)
		}
	}
	r.removeMetrics(imgPrefetch)

	controllerutil.RemoveFinalizer(imgPrefetch, constants.ImagePrefetchFinalizer)
	return r.Update(ctx, imgPrefetch)
}

func (r *ImagePrefetchReconciler) selectTargetNodes(ctx context.Context, imgPrefetch *ofenv1.ImagePrefetch) ([]string, error) {
	logger := log.FromContext(ctx)

	opts := []client.ListOption{}
	if !util.IsLabelSelectorEmpty(&imgPrefetch.Spec.NodeSelector) {
		selector, err := metav1.LabelSelectorAsSelector(&imgPrefetch.Spec.NodeSelector)
		if err != nil {
			return nil, fmt.Errorf("failed to parse selector: %w", err)
		}
		opts = append(opts, &client.MatchingLabelsSelector{Selector: selector})
	}

	allNodes := &corev1.NodeList{}
	if err := r.List(ctx, allNodes, opts...); err != nil {
		return nil, err
	}
	readyNodes := filterReadyNodes(allNodes.Items)

	if imgPrefetch.Spec.AllNodes {
		return getNodeNames(readyNodes), nil
	}

	if imgPrefetch.Spec.Replicas > 0 {
		needsNodeSelection := isNeedNodeSelection(imgPrefetch, readyNodes)
		if needsNodeSelection {
			nodes, err := selectNodesByReplicas(imgPrefetch, readyNodes)
			if err != nil {
				return nil, fmt.Errorf("failed to select nodes by replicas: %w", err)
			}
			logger.Info("selected nodes by replicas", "nodes", nodes)

			return nodes, nil
		}

		return imgPrefetch.Status.SelectedNodes, nil
	}

	return nil, fmt.Errorf("failed to select target nodes")
}

func filterReadyNodes(nodes []corev1.Node) []corev1.Node {
	var readyNodes []corev1.Node
	for _, node := range nodes {
		if util.IsNodeReady(&node) {
			readyNodes = append(readyNodes, node)
		}
	}
	return readyNodes
}

func isNeedNodeSelection(imgPrefetch *ofenv1.ImagePrefetch, readyNodes []corev1.Node) bool {
	if len(imgPrefetch.Status.SelectedNodes) == 0 {
		return true
	}

	if imgPrefetch.Generation != imgPrefetch.Status.ObservedGeneration {
		return true
	}

	readyNodesName := getNodeNames(readyNodes)
	containUnhealthyNodes := false
	for _, node := range imgPrefetch.Status.SelectedNodes {
		if !slices.Contains(readyNodesName, node) {
			containUnhealthyNodes = true
			break
		}
	}

	return containUnhealthyNodes
}

func getNodeNames(nodes []corev1.Node) []string {
	nodeNames := make([]string, 0, len(nodes))
	for _, node := range nodes {
		nodeNames = append(nodeNames, node.Name)
	}

	return nodeNames
}

func selectNodesByReplicas(imgPrefetch *ofenv1.ImagePrefetch, readyNodes []corev1.Node) ([]string, error) {
	var selectNodes []corev1.Node
	targetReplicas := imgPrefetch.Spec.Replicas

	if len(readyNodes) < targetReplicas {
		return nil, fmt.Errorf("not enough nodes available: %d < %d", len(readyNodes), targetReplicas)
	}

	readyNodesMap := make(map[string]corev1.Node)
	for _, node := range readyNodes {
		readyNodesMap[node.Name] = node
	}

	readyNodesName := getNodeNames(readyNodes)
	for _, nodeName := range imgPrefetch.Status.SelectedNodes {
		if len(selectNodes) >= targetReplicas {
			return getNodeNames(selectNodes), nil
		}
		if slices.Contains(readyNodesName, nodeName) {
			selectNodes = append(selectNodes, readyNodesMap[nodeName])
		}
	}

	for i := 0; i < len(readyNodes); i++ {
		if len(selectNodes) >= targetReplicas {
			return getNodeNames(selectNodes), nil
		}

		candidates := filterSelectNodes(readyNodes, selectNodes)
		if len(candidates) == 0 {
			return nil, fmt.Errorf("no more nodes available for selection")
		}

		zoneCount := getZoneCount(selectNodes)
		sort.Slice(candidates, func(i, j int) bool {
			si := scoreNode(candidates[i], zoneCount)
			sj := scoreNode(candidates[j], zoneCount)
			return si < sj
		})
		selectNodes = append(selectNodes, candidates[0])
	}

	return getNodeNames(selectNodes), nil
}

func getZoneCount(selectedNodes []corev1.Node) map[string]int {
	zoneCount := make(map[string]int)
	for _, node := range selectedNodes {
		zone := node.Labels[corev1.LabelTopologyZone]
		zoneCount[zone]++
	}
	return zoneCount
}

func filterSelectNodes(readyNodes []corev1.Node, selectedNodes []corev1.Node) []corev1.Node {
	var candidates []corev1.Node
	selectedSet := make(map[string]bool)
	for _, node := range selectedNodes {
		selectedSet[node.Name] = true
	}
	for _, node := range readyNodes {
		if !selectedSet[node.Name] {
			candidates = append(candidates, node)
		}
	}
	return candidates
}

func scoreNode(node corev1.Node, zoneCount map[string]int) int {
	zone := node.Labels[corev1.LabelTopologyZone]
	return zoneCount[zone]
}

func (r *ImagePrefetchReconciler) createOrUpdateNodeImageSet(ctx context.Context, imgPrefetch *ofenv1.ImagePrefetch, selectedNodes []string) error {
	logger := log.FromContext(ctx)

	var nodeImageSetList ofenv1.NodeImageSetList
	if err := r.List(ctx, &nodeImageSetList, client.MatchingLabels(map[string]string{
		constants.OwnerImagePrefetchNamespace: imgPrefetch.Namespace,
		constants.OwnerImagePrefetchName:      imgPrefetch.Name,
	})); err != nil {
		return fmt.Errorf("failed to list NodeImageSets: %w", err)
	}

	existingNodeImageSets := make(map[string]*ofenv1.NodeImageSet, len(nodeImageSetList.Items))
	for i := range nodeImageSetList.Items {
		existingNodeImageSets[nodeImageSetList.Items[i].Name] = &nodeImageSetList.Items[i]
	}

	maxNodeImageSetsToProcess := getMaxNodeImageSetsToCreate(nodeImageSetList, r.MaxConcurrentNodeImageSetCreations, len(selectedNodes), imgPrefetch.Generation)
	selectNodes := map[string]struct{}{}
	for i, nodeName := range selectedNodes {
		// Limit the number of NodeImageSets created or updated in one reconciliation loop
		if i >= maxNodeImageSetsToProcess {
			return nil
		}

		selectNodes[nodeName] = struct{}{}
		nodeImageSetName, err := getNodeImageSetName(imgPrefetch, nodeName)
		if err != nil {
			return fmt.Errorf("failed to get NodeImageSet name: %w", err)
		}

		registryPolicy := ofenv1.RegistryPolicyMirrorOnly
		if i < r.ImagePullNodeLimit {
			registryPolicy = ofenv1.RegistryPolicyDefault
		}

		nodeImageSet := ofenv1apply.NodeImageSet(nodeImageSetName).
			WithLabels(labelSet(imgPrefetch, nodeName)).
			WithSpec(ofenv1apply.NodeImageSetSpec().
				WithImages(imgPrefetch.Spec.Images...).
				WithRegistryPolicy(registryPolicy).
				WithNodeName(nodeName).
				WithImagePullSecrets(imgPrefetch.Spec.ImagePullSecrets...).
				WithImagePrefetchGeneration(imgPrefetch.Generation),
			)

		if current, ok := existingNodeImageSets[nodeImageSetName]; ok {
			upToDate, err := isNodeImageSetUpToDate(current, nodeImageSet)
			if err != nil {
				// Log the error and continue to apply.
				// If we failed the reconciliation here, it could be blocked permanently,
				// because the retry processes NodeImageSets in the same order and may fail at the same one again.
				logger.Error(err, "failed to compare NodeImageSet, applying it anyway", "name", nodeImageSetName)
			} else if upToDate {
				continue
			}
		}

		if err := r.Apply(ctx, nodeImageSet, client.FieldOwner(constants.ImagePrefetchFieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("failed to apply NodeImageSet: %w", err)
		}
	}

	// Delete unnecessary NodeImageSets
	nodeImageSetList = ofenv1.NodeImageSetList{}
	if err := r.List(ctx, &nodeImageSetList, client.MatchingLabels(map[string]string{
		constants.OwnerImagePrefetchNamespace: imgPrefetch.Namespace,
		constants.OwnerImagePrefetchName:      imgPrefetch.Name,
	})); err != nil {
		return fmt.Errorf("failed to list NodeImageSets: %w", err)
	}

	for _, nodeImageSet := range nodeImageSetList.Items {
		if _, ok := selectNodes[nodeImageSet.Spec.NodeName]; !ok {
			if err := r.Delete(ctx, &nodeImageSet); err != nil {
				if errors.IsNotFound(err) {
					// already deleted
					continue
				}
				return fmt.Errorf("failed to delete NodeImageSet: %w", err)
			}

			logger.Info("delete NodeImageSet", "name", nodeImageSet.Name)
		}
	}

	return nil
}

// isNodeImageSetUpToDate returns true if the NodeImageSet already has the configuration that would be applied.
// It compares only the fields owned by the field manager of ImagePrefetch controller.
func isNodeImageSetUpToDate(current *ofenv1.NodeImageSet, desired *ofenv1apply.NodeImageSetApplyConfiguration) (bool, error) {
	extracted, err := ofenv1apply.ExtractNodeImageSet(current, constants.ImagePrefetchFieldManager)
	if err != nil {
		return false, err
	}
	return equality.Semantic.DeepEqual(extracted, desired), nil
}

func getMaxNodeImageSetsToCreate(currentNodeImageSets ofenv1.NodeImageSetList, maxConcurrentNodeImageSetCreations int, desiredNodeImageSetsCount int, generation int64) int {
	var readyNodeImageSetsCount = 0

	for _, nodeImageSet := range currentNodeImageSets.Items {
		if meta.IsStatusConditionTrue(nodeImageSet.Status.Conditions, ofenv1.ConditionImageAvailable) &&
			nodeImageSet.Spec.ImagePrefetchGeneration == generation &&
			len(nodeImageSet.Spec.Images) == len(nodeImageSet.Status.ContainerImageStatuses) {
			readyNodeImageSetsCount++
		}
	}

	if readyNodeImageSetsCount < desiredNodeImageSetsCount {
		return readyNodeImageSetsCount + maxConcurrentNodeImageSetCreations
	}
	return desiredNodeImageSetsCount
}

func labelSet(imgPrefetch *ofenv1.ImagePrefetch, nodeName string) map[string]string {
	return map[string]string{
		constants.OwnerImagePrefetchNamespace: imgPrefetch.Namespace,
		constants.OwnerImagePrefetchName:      imgPrefetch.Name,
		constants.NodeName:                    nodeName,
	}
}

func getNodeImageSetName(imgPrefetch *ofenv1.ImagePrefetch, nodeName string) (string, error) {
	name := imgPrefetch.Name
	namespace := imgPrefetch.Namespace
	hasher := sha1.New()
	if _, err := io.WriteString(hasher, name+"\000"+namespace+"\000"+nodeName); err != nil {
		return "", fmt.Errorf("failed to write string to sha1: %w", err)
	}
	hash := hex.EncodeToString(hasher.Sum(nil))
	return fmt.Sprintf("%s-%s-%s", constants.NodeImageSetNamePrefix, name, hash[:8]), nil
}

func (r *ImagePrefetchReconciler) updateStatus(ctx context.Context, imgPrefetch *ofenv1.ImagePrefetch, selectedNodes []string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	imgPrefetchSSA := ofenv1apply.ImagePrefetch(imgPrefetch.Name, imgPrefetch.Namespace).
		WithStatus(
			ofenv1apply.ImagePrefetchStatus().
				WithObservedGeneration(imgPrefetch.Generation).
				WithSelectedNodes(selectedNodes...),
		)

	result := ctrl.Result{RequeueAfter: 10 * time.Second}

	nodeImageSets := &ofenv1.NodeImageSetList{}
	if err := r.List(ctx, nodeImageSets, client.MatchingLabels(map[string]string{
		constants.OwnerImagePrefetchNamespace: imgPrefetch.Namespace,
		constants.OwnerImagePrefetchName:      imgPrefetch.Name,
	})); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list NodeImageSets: %w", err)
	}

	status := calculateStatus(selectedNodes, nodeImageSets, imgPrefetch.Generation)
	imgPrefetchSSA.Status.WithDesiredNodes(status.desiredNodes)
	imgPrefetchSSA.Status.WithImagePulledNodes(status.availableNodes)
	imgPrefetchSSA.Status.WithImagePullingNodes(status.pullingNodes)
	imgPrefetchSSA.Status.WithImagePullFailedNodes(status.pullFailedNodes)

	if len(nodeImageSets.Items) == len(selectedNodes) {
		imgPrefetchSSA.Status.WithConditions(
			newCondition(imgPrefetch.Status.Conditions, ofenv1.ConditionNodeImageSetsCreated, metav1.ConditionTrue, "NodeImageSetsCreated", "All NodeImageSets have been created"),
		)
	} else {
		imgPrefetchSSA.Status.WithConditions(
			newCondition(imgPrefetch.Status.Conditions, ofenv1.ConditionNodeImageSetsCreated, metav1.ConditionFalse, "NodeImageSetsCreating", "Waiting for all NodeImageSets to be created"),
		)
	}

	if status.availableNodes == status.desiredNodes {
		logger.Info("ImagePrefetch is ready", "name", imgPrefetch.Name)
		imgPrefetchSSA.Status.WithConditions(
			newCondition(imgPrefetch.Status.Conditions, ofenv1.ConditionReady, metav1.ConditionTrue, "ImagePrefetchReady", "All nodes have the desired image"),
		)
		result = ctrl.Result{}
	} else {
		imgPrefetchSSA.Status.WithConditions(
			newCondition(imgPrefetch.Status.Conditions, ofenv1.ConditionReady, metav1.ConditionFalse, "ImagePrefetchProgressing", "Waiting for all nodes to pull the image"),
		)
	}

	if status.pullFailedNodes > 0 {
		imgPrefetchSSA.Status.WithConditions(
			newCondition(imgPrefetch.Status.Conditions, ofenv1.ConditionNoImagePullFailed, metav1.ConditionFalse, "ImagePrefetchFailed", "Some nodes failed to pull the image"),
		)
	} else {
		imgPrefetchSSA.Status.WithConditions(
			newCondition(imgPrefetch.Status.Conditions, ofenv1.ConditionNoImagePullFailed, metav1.ConditionTrue, "NoImagePullFailed", "No nodes have failed to pull the image"),
		)
	}

	if err := r.SubResource("status").Apply(ctx, imgPrefetchSSA, client.ForceOwnership, client.FieldOwner(constants.ImagePrefetchFieldManager)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update ImagePrefetch status: %w", err)
	}

	r.setMetrics(imgPrefetch)

	return result, nil
}

func newCondition(current []metav1.Condition, conditionType string, status metav1.ConditionStatus, reason, message string) *metav1apply.ConditionApplyConfiguration {
	lastTransitionTime := metav1.Now()
	if c := meta.FindStatusCondition(current, conditionType); c != nil && c.Status == status {
		lastTransitionTime = c.LastTransitionTime
	}

	return metav1apply.Condition().
		WithType(conditionType).
		WithStatus(status).
		WithReason(reason).
		WithMessage(message).
		WithLastTransitionTime(lastTransitionTime)
}

type NodeImageSetStatus struct {
	desiredNodes    int
	availableNodes  int
	pullingNodes    int
	pullFailedNodes int
}

func calculateStatus(selectNodes []string, nodeImageSets *ofenv1.NodeImageSetList, generation int64) NodeImageSetStatus {
	status := NodeImageSetStatus{}
	status.desiredNodes = len(selectNodes)

	for _, nodeImageSet := range nodeImageSets.Items {
		if nodeImageSet.Spec.ImagePrefetchGeneration != generation {
			// Skip if NodeImageSet has an old generation of ImagePrefetch.
			continue
		}

		if nodeImageSet.Generation != nodeImageSet.Status.ObservedGeneration {
			// Skip if NodeImageSet is not yet updated.
			continue
		}

		if nodeImageSet.Status.Conditions == nil {
			continue
		}

		if meta.IsStatusConditionTrue(nodeImageSet.Status.Conditions, ofenv1.ConditionImageAvailable) {
			status.availableNodes++
		}
		if !meta.IsStatusConditionTrue(nodeImageSet.Status.Conditions, ofenv1.ConditionImageDownloadSucceeded) {
			status.pullFailedNodes++
		}
		if !meta.IsStatusConditionTrue(nodeImageSet.Status.Conditions, ofenv1.ConditionImageAvailable) {
			status.pullingNodes++
		}
	}

	return status
}

func (r *ImagePrefetchReconciler) setMetrics(imgPrefetch *ofenv1.ImagePrefetch) {
	readyCondition := meta.FindStatusCondition(imgPrefetch.Status.Conditions, ofenv1.ConditionReady)
	if readyCondition != nil && readyCondition.Status == metav1.ConditionTrue {
		metrics.ReadyVec.WithLabelValues(imgPrefetch.Namespace, imgPrefetch.Name).Set(1)
	} else {
		metrics.ReadyVec.WithLabelValues(imgPrefetch.Namespace, imgPrefetch.Name).Set(0)
	}

	metrics.CreatedTimestampVec.WithLabelValues(imgPrefetch.Namespace, imgPrefetch.Name).Set(float64(imgPrefetch.CreationTimestamp.Unix()))
	if readyCondition != nil {
		metrics.ReadyLastTransitionTimestampVec.WithLabelValues(imgPrefetch.Namespace, imgPrefetch.Name).Set(float64(readyCondition.LastTransitionTime.Unix()))
	}

	metrics.ImagePulledNodesVec.WithLabelValues(imgPrefetch.Namespace, imgPrefetch.Name).Set(float64(imgPrefetch.Status.ImagePulledNodes))
	metrics.ImagePullFailedNodesVec.WithLabelValues(imgPrefetch.Namespace, imgPrefetch.Name).Set(float64(imgPrefetch.Status.ImagePullFailedNodes))
}

func (r *ImagePrefetchReconciler) removeMetrics(imgPrefetch *ofenv1.ImagePrefetch) {
	metrics.ReadyVec.DeleteLabelValues(imgPrefetch.Namespace, imgPrefetch.Name)
	metrics.ImagePulledNodesVec.DeleteLabelValues(imgPrefetch.Namespace, imgPrefetch.Name)
	metrics.ImagePullFailedNodesVec.DeleteLabelValues(imgPrefetch.Namespace, imgPrefetch.Name)
	metrics.CreatedTimestampVec.DeleteLabelValues(imgPrefetch.Namespace, imgPrefetch.Name)
	metrics.ReadyLastTransitionTimestampVec.DeleteLabelValues(imgPrefetch.Namespace, imgPrefetch.Name)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ImagePrefetchReconciler) SetupWithManager(mgr ctrl.Manager) error {
	nodeImageSetHandler := handler.EnqueueRequestsFromMapFunc(
		func(ctx context.Context, obj client.Object) []ctrl.Request {
			nodeImageSet := obj.(*ofenv1.NodeImageSet)

			return []ctrl.Request{
				{
					NamespacedName: types.NamespacedName{
						Namespace: nodeImageSet.Labels[constants.OwnerImagePrefetchNamespace],
						Name:      nodeImageSet.Labels[constants.OwnerImagePrefetchName],
					},
				},
			}
		})

	nodeHandler := handler.EnqueueRequestsFromMapFunc(
		func(ctx context.Context, obj client.Object) []ctrl.Request {
			node := obj.(*corev1.Node)
			imagePrefetchList := &ofenv1.ImagePrefetchList{}
			err := r.List(ctx, imagePrefetchList)
			if err != nil {
				return nil
			}

			var requests []ctrl.Request
			for _, imgPrefetch := range imagePrefetchList.Items {
				if imgPrefetch.Spec.AllNodes {
					if util.IsLabelSelectorEmpty(&imgPrefetch.Spec.NodeSelector) {
						requests = append(requests, ctrl.Request{
							NamespacedName: types.NamespacedName{
								Namespace: imgPrefetch.Namespace,
								Name:      imgPrefetch.Name,
							},
						})
						continue
					}

					selector, err := metav1.LabelSelectorAsSelector(&imgPrefetch.Spec.NodeSelector)
					if err != nil {
						return nil
					}
					if selector.Matches(labels.Set(node.Labels)) {
						requests = append(requests, ctrl.Request{
							NamespacedName: types.NamespacedName{
								Namespace: imgPrefetch.Namespace,
								Name:      imgPrefetch.Name,
							},
						})
					}
					continue
				}

				if slices.Contains(imgPrefetch.Status.SelectedNodes, node.Name) {
					requests = append(requests, ctrl.Request{
						NamespacedName: types.NamespacedName{
							Namespace: imgPrefetch.Namespace,
							Name:      imgPrefetch.Name,
						},
					})
				}
			}

			return requests
		})

	return ctrl.NewControllerManagedBy(mgr).
		For(&ofenv1.ImagePrefetch{}).
		Watches(
			&ofenv1.NodeImageSet{},
			nodeImageSetHandler,
			builder.WithPredicates(
				predicate.Funcs{
					CreateFunc: func(e event.CreateEvent) bool {
						return false
					},
					UpdateFunc: func(e event.UpdateEvent) bool {
						return true
					},
					DeleteFunc: func(e event.DeleteEvent) bool {
						return true
					},
				},
			),
		).
		Watches(
			&corev1.Node{},
			nodeHandler,
			builder.WithPredicates(
				predicate.Funcs{
					CreateFunc: func(e event.CreateEvent) bool {
						return true
					},
					UpdateFunc: func(e event.UpdateEvent) bool {
						oldNode := e.ObjectOld.(*corev1.Node)
						newNode := e.ObjectNew.(*corev1.Node)
						// change node status from not ready to ready
						if !util.IsNodeReady(oldNode) && util.IsNodeReady(newNode) {
							return true
						}
						// change node status from ready to not ready
						if util.IsNodeReady(oldNode) && !util.IsNodeReady(newNode) {
							return true
						}

						return false
					},
					DeleteFunc: func(e event.DeleteEvent) bool {
						return true
					},
				},
			),
		).
		Complete(r)
}
