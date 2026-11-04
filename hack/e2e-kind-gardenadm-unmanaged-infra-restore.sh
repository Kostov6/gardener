#!/usr/bin/env bash
#
# SPDX-FileCopyrightText: Contributors to the Gardener project
#
# SPDX-License-Identifier: Apache-2.0

set -o nounset
set -o pipefail
set -o errexit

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
