set -o nounset
set -o pipefail
set -o errexit

make gind-down

./hack/gardenadm-restore-clean-orphaned-resources.sh

make gind-up GARDENADM_INIT_FLAGS="--log-level=debug" SCENARIO=join

make test-e2e-local-gardenadm-unmanaged-infra-restore
