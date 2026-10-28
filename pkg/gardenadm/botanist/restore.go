// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package botanist

import (
	"context"
	"fmt"
	"time"

	druidcorev1alpha1 "github.com/gardener/etcd-druid/api/core/v1alpha1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gardener/gardener/pkg/api/indexer"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	resourcesv1alpha1 "github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	"github.com/gardener/gardener/pkg/component/etcd/etcd"
	ctrlinstutils "github.com/gardener/gardener/pkg/gardenlet/controller/controllerinstallation/utils"
	"github.com/gardener/gardener/pkg/gardenlet/operation/botanist"
	"github.com/gardener/gardener/pkg/utils/flow"
	kubernetesutils "github.com/gardener/gardener/pkg/utils/kubernetes"
	"github.com/gardener/gardener/pkg/utils/retry"
)

// annotationRestartSystemdServices is the Node annotation the gardener-node-agent watches to restart systemd services.
// Its value is a comma-separated list of systemd unit names. gardenadm sets it to trigger a kubelet restart on
// surviving worker Nodes; the gardener-node-agent removes it again once the restart has been performed.
const annotationRestartSystemdServices = "worker.gardener.cloud/restart-systemd-services"

// DeletePriorNode deletes the Node object of the prior control plane Node that was lost during the disaster.
func (b *GardenadmBotanist) DeletePriorNode(ctx context.Context, realClient client.Client, priorNodeName string) error {
	if priorNodeName == "" {
		return fmt.Errorf("priorNodeName must not be empty")
	}

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: priorNodeName}}
	b.Logger.Info("Deleting prior Node", "node", client.ObjectKeyFromObject(node))

	return kubernetesutils.DeleteObject(ctx, realClient, node)
}

// ForceDeletePriorNodePods force-deletes all Pods that were running on the prior control plane Node
// that was lost during the disaster.
func (b *GardenadmBotanist) ForceDeletePriorNodePods(ctx context.Context, realClient client.Client, priorNodeName string) error {
	if priorNodeName == "" {
		return fmt.Errorf("priorNodeName must not be empty")
	}

	podList := &corev1.PodList{}
	if err := realClient.List(ctx, podList, client.MatchingFields{indexer.PodNodeName: priorNodeName}); err != nil {
		return fmt.Errorf("failed listing Pods: %w", err)
	}

	var (
		taskFns []flow.TaskFn

		forceDeleteOptions = &client.DeleteOptions{
			GracePeriodSeconds: new(int64(0)),
			PropagationPolicy:  new(metav1.DeletePropagationBackground),
		}
	)
	for _, pod := range podList.Items {
		taskFns = append(taskFns, func(ctx context.Context) error {
			b.Logger.Info("Force deleting Pod", "pod", client.ObjectKeyFromObject(&pod), "nodeName", pod.Spec.NodeName)
			if err := realClient.Delete(ctx, &pod, forceDeleteOptions); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed force deleting Pod %s: %w", client.ObjectKeyFromObject(&pod), err)
			}

			return nil
		})
	}

	return flow.ParallelN(5, taskFns...)(ctx)
}

// DeleteStaleOperatingSystemConfigSecret deletes the gardener-node-agent OperatingSystemConfig Secret restored from the
// ETCD snapshot. It carries the *managed* etcd static-pod manifests under the content-independent Secret name, so
// deleting it lets the subsequent MigrateSecrets task reinstall the *bootstrap*-content Secret under the same name -
// mirroring the healthy lineage of `gardenadm init`. The later etcd-druid transition then rewrites the Secret with
// managed content.
func (b *GardenadmBotanist) DeleteStaleOperatingSystemConfigSecret(ctx context.Context, realClient client.Client) error {
	if b.operatingSystemConfigSecret == nil {
		return fmt.Errorf("operating system config secret is nil, make sure to call createOperatingSystemConfigSecretForNodeAgent() first")
	}

	return client.IgnoreNotFound(realClient.Delete(ctx, b.operatingSystemConfigSecret))
}

// FinalizeGardenerNodeAgentManagedResource removes the finalizers from the shoot-gardener-node-agent ManagedResource
// restored from the ETCD snapshot and deletes it. During the restore bootstrap no gardener-resource-manager is running
// to remove its finalizer, so a plain delete would leave the ManagedResource stuck in Terminating. It is a no-op if the
// ManagedResource is absent. The ManagedResource must be gone before DeleteStaleOperatingSystemConfigSecret deletes the
// Secret, otherwise a later gardener-resource-manager reconciliation would recreate the stale Secret.
func (b *GardenadmBotanist) FinalizeGardenerNodeAgentManagedResource(ctx context.Context, realClient client.Client) error {
	managedResource := &resourcesv1alpha1.ManagedResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      botanist.GardenerNodeAgentManagedResourceName,
			Namespace: b.Shoot.ControlPlaneNamespace,
		},
	}
	if err := realClient.Get(ctx, client.ObjectKeyFromObject(managedResource), managedResource); err != nil {
		return client.IgnoreNotFound(err)
	}

	if len(managedResource.Finalizers) > 0 {
		patch := client.MergeFrom(managedResource.DeepCopy())
		managedResource.SetFinalizers(nil)

		b.Logger.Info("Removing ManagedResource finalizers", "managedResource", client.ObjectKeyFromObject(managedResource))
		if err := realClient.Patch(ctx, managedResource, patch); err != nil {
			return fmt.Errorf("failed removing finalizers from ManagedResource %s: %w", client.ObjectKeyFromObject(managedResource), err)
		}
	}

	b.Logger.Info("Deleting ManagedResource", "managedResource", client.ObjectKeyFromObject(managedResource))
	if err := realClient.Delete(ctx, managedResource); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed deleting ManagedResource %s: %w", client.ObjectKeyFromObject(managedResource), err)
	}

	ctxWithTimeout, cancel := context.WithTimeout(ctx, 1*time.Minute)
	defer cancel()

	b.Logger.Info("Waiting for ManagedResource to be cleaned up", "managedResource", client.ObjectKeyFromObject(managedResource))
	if err := kubernetesutils.WaitUntilResourceDeleted(ctxWithTimeout, realClient, managedResource, 10*time.Second); err != nil {
		return fmt.Errorf("failed waiting until ManagedResource %s is cleaned up: %w", client.ObjectKeyFromObject(managedResource), err)
	}

	return nil
}

// DeleteStaleEtcdMemberLeases deletes the stale etcd member Leases restored from the ETCD snapshot and clears the
// derived Etcd.Status.Members, so etcd-druid sees an empty member set and proceeds. Otherwise its PreSync
// remove-etcd-member hook dials the recorded member endpoint, which is not up yet on a fresh restore (only the
// bootstrap etcd on 127.0.0.1 is), and the reconcile deadlocks before scaling up the managed etcd.
//
// The restored etcd-druid ValidatingWebhookConfiguration is deleted first: it guards these Lease deletions with
// FailurePolicy=Fail but is unreachable while druid is down. The init flow's druid bootstrap recreates it.
//
// Only member Leases are targeted (via druidcorev1alpha1.GetMemberLeaseNames), never the snapshot Leases that
// etcd-backup-restore depends on. No-op when nothing exists.
func (b *GardenadmBotanist) DeleteStaleEtcdMemberLeases(ctx context.Context, realClient client.Client) error {
	webhookConfig := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: etcd.Druid}}
	b.Logger.Info("Deleting etcd-druid ValidatingWebhookConfiguration", "validatingWebhookConfiguration", client.ObjectKeyFromObject(webhookConfig))
	if err := realClient.Delete(ctx, webhookConfig); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed deleting etcd-druid ValidatingWebhookConfiguration %s: %w", client.ObjectKeyFromObject(webhookConfig), err)
	}

	etcdList := &druidcorev1alpha1.EtcdList{}
	if err := realClient.List(ctx, etcdList, client.InNamespace(b.Shoot.ControlPlaneNamespace)); err != nil {
		return fmt.Errorf("failed listing Etcds: %w", err)
	}

	for _, etcd := range etcdList.Items {
		for _, leaseName := range druidcorev1alpha1.GetMemberLeaseNames(&etcd) {
			lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: leaseName, Namespace: etcd.Namespace}}
			b.Logger.Info("Deleting stale etcd member Lease", "lease", client.ObjectKeyFromObject(lease))
			if err := realClient.Delete(ctx, lease); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed deleting etcd member Lease %s: %w", client.ObjectKeyFromObject(lease), err)
			}
		}

		if len(etcd.Status.Members) > 0 {
			patch := client.MergeFrom(etcd.DeepCopy())
			etcd.Status.Members = nil
			b.Logger.Info("Clearing stale Etcd status members", "etcd", client.ObjectKeyFromObject(&etcd))
			if err := realClient.Status().Patch(ctx, &etcd, patch); err != nil {
				return fmt.Errorf("failed clearing status members of Etcd %s: %w", client.ObjectKeyFromObject(&etcd), err)
			}
		}
	}

	return nil
}

// DeleteStaleExtensionManagedResources deletes the extension ManagedResources (and their backing Secrets) restored from
// the ETCD snapshot, i.e. those managed by a ControllerInstallation (identified via the controllerinstallation-name
// label). The restored Secrets carry the pod-network (non-bootstrap) extension manifests, so the gardener-resource-manager
// reconciler would otherwise revert the bootstrap (host-network, control-plane-Node-pinned) extension Deployments that
// `gardenadm restore` renders. Deleting them lets the init flow's extension reconcile recreate them in bootstrap mode;
// the self-hosted shoot's gardenlet reconcile re-applies the pod-network variant later. No-op when nothing exists.
func (b *GardenadmBotanist) DeleteStaleExtensionManagedResources(ctx context.Context, realClient client.Client) error {
	managedResourceList := &resourcesv1alpha1.ManagedResourceList{}
	if err := realClient.List(ctx, managedResourceList,
		client.InNamespace(b.Shoot.ControlPlaneNamespace),
		client.HasLabels{ctrlinstutils.LabelKeyControllerInstallationName},
	); err != nil {
		return fmt.Errorf("failed listing extension ManagedResources: %w", err)
	}

	for _, managedResource := range managedResourceList.Items {
		b.Logger.Info("Deleting stale extension ManagedResource", "managedResource", client.ObjectKeyFromObject(&managedResource))
		if err := realClient.Delete(ctx, &managedResource); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed deleting extension ManagedResource %s: %w", client.ObjectKeyFromObject(&managedResource), err)
		}

		for _, secretRef := range managedResource.Spec.SecretRefs {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretRef.Name, Namespace: managedResource.Namespace}}
			if err := realClient.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed deleting extension ManagedResource Secret %s: %w", client.ObjectKeyFromObject(secret), err)
			}
		}
	}

	return nil
}

// ScaleDownGardenlet scales the gardenlet Deployment restored from the ETCD snapshot to zero replicas and force-deletes
// its Pods so that gardenlet cannot interfere with the restore flow. If the gardenlet Deployment does not exist (e.g.
// the snapshot predates `gardenadm connect`), the function is a no-op.
func (b *GardenadmBotanist) ScaleDownGardenlet(ctx context.Context, realClient client.Client) error {
	gardenletKey := client.ObjectKey{Namespace: b.Shoot.ControlPlaneNamespace, Name: v1beta1constants.DeploymentNameGardenlet}

	deployment := &appsv1.Deployment{}
	if err := realClient.Get(ctx, gardenletKey, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed getting gardenlet Deployment: %w", err)
	}

	b.Logger.Info("Scaling down gardenlet Deployment to prevent interference with restore", "deployment", gardenletKey, "previousReplicas", ptr.Deref(deployment.Spec.Replicas, 1))
	if err := kubernetesutils.ScaleDeployment(ctx, realClient, gardenletKey, 0); err != nil {
		return fmt.Errorf("failed scaling down gardenlet Deployment: %w", err)
	}

	b.Logger.Info("Force deleting gardenlet Pods", "deployment", gardenletKey)
	if err := realClient.DeleteAllOf(ctx, &corev1.Pod{},
		client.InNamespace(b.Shoot.ControlPlaneNamespace),
		client.MatchingLabels(deployment.Spec.Selector.MatchLabels),
		&client.DeleteAllOfOptions{DeleteOptions: client.DeleteOptions{
			GracePeriodSeconds: new(int64(0)),
			PropagationPolicy:  new(metav1.DeletePropagationBackground),
		}},
	); err != nil {
		return fmt.Errorf("failed force deleting gardenlet Pods: %w", err)
	}

	return nil
}

// ScaleUpGardenlet scales the gardenlet Deployment back to 2 replicas after the restore completes and waits until the
// Deployment is available. It is a no-op when the Deployment does not exist (e.g. the snapshot predates `gardenadm
// connect`).
func (b *GardenadmBotanist) ScaleUpGardenlet(ctx context.Context, realClient client.Client) error {
	gardenletKey := client.ObjectKey{Namespace: b.Shoot.ControlPlaneNamespace, Name: v1beta1constants.DeploymentNameGardenlet}

	if err := realClient.Get(ctx, gardenletKey, &appsv1.Deployment{}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed getting gardenlet Deployment: %w", err)
	}

	var replicas int32 = 2

	b.Logger.Info("Scaling up gardenlet Deployment after restore", "deployment", gardenletKey, "replicas", replicas)
	if err := kubernetesutils.ScaleDeployment(ctx, realClient, gardenletKey, replicas); err != nil {
		return fmt.Errorf("failed scaling up gardenlet Deployment: %w", err)
	}

	b.Logger.Info("Waiting until gardenlet Deployment is available", "deployment", gardenletKey)
	// HACK(dirty): the nodeSelector pin confines gardenlet to the control-plane Node, which during restore may still
	// be bootstrapping (NotReady, untolerated startup taints) for several minutes. kubernetesutils.
	// WaitUntilDeploymentScaledToDesiredReplicas caps its own wait at a shared 300s, which can expire while the pods
	// are still Pending. Use a local wait with a longer timeout until the proper fix (wait for the control-plane Node
	// to become Ready first) lands.
	if err := retry.UntilTimeout(ctx, 5*time.Second, 15*time.Minute, func(ctx context.Context) (bool, error) {
		deployment := &appsv1.Deployment{}
		if err := realClient.Get(ctx, gardenletKey, deployment); err != nil {
			return retry.SevereError(err)
		}
		if deployment.Generation != deployment.Status.ObservedGeneration {
			return retry.MinorError(fmt.Errorf("gardenlet Deployment not observed at latest generation (%d/%d)", deployment.Status.ObservedGeneration, deployment.Generation))
		}
		if deployment.Status.Replicas == replicas && deployment.Status.AvailableReplicas == replicas {
			return retry.Ok()
		}
		return retry.MinorError(fmt.Errorf("gardenlet Deployment currently has %d available replicas, desired %d", deployment.Status.AvailableReplicas, replicas))
	}); err != nil {
		return fmt.Errorf("failed waiting for gardenlet Deployment to become available: %w", err)
	}

	return nil
}

// RestartKubeletOnWorkerNodes triggers a kubelet restart on all surviving worker Nodes by setting the
// `worker.gardener.cloud/restart-systemd-services` annotation, which the gardener-node-agent acts upon, and then waits
// until the gardener-node-agent has removed the annotation again on every annotated Node. This confirms the restart was
// actually processed rather than merely requested.
//
// Worker Nodes survive the disaster (only the control plane Node is lost/restored), so their kubelets keep the Pods
// from the prior cluster in their local cache. After the control plane is restored, the API server's Node authorizer
// graph has no edge for those stale Pods, so kubelet status syncs are denied ("no relationship found between node ...
// and this object"). Because the API returns a forbidden (not a not-found) error, the kubelet never evicts them and
// retries forever, starving its sync loop - which prevents newly scheduled Pods from starting and old Pods from
// terminating on the worker. Restarting the kubelet rebuilds its cache from the restored API server and clears the
// stale entries. This applies even on a same-node control-plane restore, since the worker Nodes still carry a stale
// cache regardless of whether the control-plane Node name changed.
func (b *GardenadmBotanist) RestartKubeletOnWorkerNodes(ctx context.Context, realClient client.Client) error {
	// Worker pool names vary, so select Nodes that carry the worker-pool label rather than a specific value.
	requirement, err := labels.NewRequirement(v1beta1constants.LabelWorkerPool, selection.Exists, nil)
	if err != nil {
		return fmt.Errorf("failed constructing worker pool label requirement: %w", err)
	}

	nodeList := &corev1.NodeList{}
	if err := realClient.List(ctx, nodeList, client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*requirement)}); err != nil {
		return fmt.Errorf("failed listing worker Nodes: %w", err)
	}

	var annotatedNodeNames []string
	for _, node := range nodeList.Items {
		// Skip the control plane Node - it was just restored and its kubelet cache is already fresh. Only surviving
		// worker Nodes carry a stale cache.
		if node.Name == b.HostName {
			continue
		}
		if _, ok := node.Labels[v1beta1constants.LabelNodeRoleControlPlane]; ok {
			continue
		}

		b.Logger.Info("Annotating worker Node to trigger a kubelet restart", "node", client.ObjectKeyFromObject(&node))
		patch := client.MergeFrom(node.DeepCopy())
		metav1.SetMetaDataAnnotation(&node.ObjectMeta, annotationRestartSystemdServices, v1beta1constants.OperatingSystemConfigUnitNameKubeletService)
		if err := realClient.Patch(ctx, &node, patch); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed annotating Node %s to restart kubelet: %w", client.ObjectKeyFromObject(&node), err)
		}
		annotatedNodeNames = append(annotatedNodeNames, node.Name)
	}

	if len(annotatedNodeNames) == 0 {
		return nil
	}

	b.Logger.Info("Waiting until gardener-node-agent removed the kubelet restart annotation on worker Nodes", "nodes", annotatedNodeNames)
	return retry.UntilTimeout(ctx, 2*time.Second, 5*time.Minute, func(ctx context.Context) (bool, error) {
		var pending []string
		for _, name := range annotatedNodeNames {
			node := &corev1.Node{}
			if err := realClient.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
				return retry.MinorError(fmt.Errorf("failed getting Node %s: %w", name, err))
			}
			if _, ok := node.Annotations[annotationRestartSystemdServices]; ok {
				pending = append(pending, name)
			}
		}

		if len(pending) > 0 {
			return retry.MinorError(fmt.Errorf("kubelet restart annotation still present on worker Nodes %v", pending))
		}
		return retry.Ok()
	})
}
