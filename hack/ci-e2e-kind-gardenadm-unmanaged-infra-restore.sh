#!/usr/bin/env bash
#
# SPDX-FileCopyrightText: Contributors to the Gardener project
#
# SPDX-License-Identifier: Apache-2.0

set -o nounset
set -o pipefail
set -o errexit

# source $(dirname "${0}")/ci-common.sh

# clamp_mss_to_pmtu

# # export all container logs and events after test execution, then tear down both clusters
# trap "
#   ( git checkout -- dev-setup/gardenadm/resources/base/shoot.yaml )
#   ( export_artifacts_host_services; export_artifacts_infra; export_artifacts_load_balancers )
#   ( export_artifacts_gind )
#   ( [[ -s $KUBECONFIG_RUNTIME_CLUSTER ]] && { export KUBECONFIG=$KUBECONFIG_RUNTIME_CLUSTER; export_artifacts 'gardener-local'; export_resource_yamls_for garden; } || true )
#   ( [[ -s $KUBECONFIG_VIRTUAL_GARDEN_CLUSTER ]] && { export KUBECONFIG=$KUBECONFIG_VIRTUAL_GARDEN_CLUSTER; export cluster_name='virtual-garden'; export_resource_yamls_for seeds shoots shootstates managedseeds controllerinstallations; } || true )
#   ( [[ -s $KUBECONFIG_SELFHOSTEDSHOOT_CLUSTER ]] && { export KUBECONFIG=$KUBECONFIG_SELFHOSTEDSHOOT_CLUSTER; export_artifacts_for_cluster 'self-hosted-shoot'; } || true )
#   ( make gind-down )
#   ( make kind-down )
# " EXIT

# The restore e2e test requires the 'worker' pool to not run system components until
# https://github.com/gardener/gardener/issues/15951 is fixed. Temporarily disable it here; the EXIT
# trap reverts the file. Mutating this tracked file in place is safe because each Prow job runs in its
# own isolated clonerefs checkout.
#
# TODO(ialidzhikov): Remove once https://github.com/gardener/gardener/issues/15951 is resolved.
yq -i '(.spec.provider.workers[] | select(.name == "worker").systemComponents.allow) = false' \
  dev-setup/gardenadm/resources/base/shoot.yaml

make gind-up GARDENADM_INIT_FLAGS="--log-level=debug" SCENARIO=join

make kind-up
make gardenadm-up SCENARIO=connect-kind

# Experimental: drive the restore spec down the --minimal-bootstrap path.
export GARDENADM_MINIMAL_BOOTSTRAP=true

make test-e2e-local-gardenadm-unmanaged-infra-restore

# Give the restored control plane a moment to settle before triggering reconcile.
sleep 180

export KUBECONFIG=dev-setup/kubeconfigs/virtual-garden/kubeconfig

# Trigger a shoot reconcile so the restored SHS does the etcd-druid takeover and
# migrates the bootstrap GRM/extensions to the pod network.
./hack/usage/shoot-operation root garden reconcile

# Wait until gardenlet has actually picked up the reconcile annotation before
# polling for completion. Otherwise wait-for.sh observes the PREVIOUS operation
# (still 'Succeeded' from the restore) and returns immediately, racing past the
# annotation-triggered reconcile that only starts a moment later. gardenlet
# removes the 'gardener.cloud/operation' annotation when it starts processing.
echo "⏳ Waiting for gardenlet to pick up the reconcile annotation for shoot/root..."
for _ in $(seq 1 60); do
  op=$(kubectl -n garden get shoot root -o jsonpath='{.metadata.annotations.gardener\.cloud/operation}')
  [ -z "$op" ] && break
  sleep 2
done

# Wait until the reconcile completes.
NAMESPACE=garden TIMEOUT=900 ./hack/usage/wait-for.sh shoot root
