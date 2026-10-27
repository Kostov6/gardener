set -o nounset
set -o pipefail
set -o errexit

make gind-down

./hack/gardenadm-restore-clean-orphaned-resources.sh

make gind-up GARDENADM_INIT_FLAGS="--log-level=debug" SCENARIO=join

# Experimental: drive the restore spec down the --minimal-bootstrap path (deploy only the bootstrap host-network
# GRM + extensions during restore, skip the pod-network redeployment/network-policies/system-components, and let the
# self-hosted shoot's reconcile deploy them). Unset this to run the proven plain-initless restore.
export GARDENADM_MINIMAL_BOOTSTRAP=true

make test-e2e-local-gardenadm-unmanaged-infra-restore
