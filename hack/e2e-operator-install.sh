#!/usr/bin/env bash
#
# Reinstall the operator from a released catalog before the E2E suite runs, so
# every run starts from a known Subscription/CSV rather than whatever install
# the cluster happened to carry.
#
# Removes any Subscription and ClusterServiceVersion from the operator
# namespace, subscribes to the package from the catalog with no startingCSV
# (OLM resolves the latest CSV in the channel), and waits for the CSV to reach
# Succeeded and the operator pod to come up.
#
# Usage:
#   hack/e2e-operator-install.sh
#
# Environment variables:
#   OLM_CHANNEL            Subscription channel (default: the channel this
#                          release stream ships on, see bundle/manifests)
#   OLM_CATALOG_SOURCE     CatalogSource name (default: redhat-operators)
#   OLM_CATALOG_NAMESPACE  CatalogSource namespace (default: openshift-marketplace)
#   SKIP_OPERATOR_INSTALL  Set to a non-empty value to skip the reinstall, for
#                          runs against an operator installed some other way
set -euo pipefail

NAMESPACE="must-gather-operator"
DEPLOYMENT="must-gather-operator"
PACKAGE="support-log-gather-operator"
SUBSCRIPTION="support-log-gather-operator"
OPERATOR_GROUP="must-gather-operator"

CHANNEL="${OLM_CHANNEL:-stable}"
CATALOG_SOURCE="${OLM_CATALOG_SOURCE:-redhat-operators}"
CATALOG_NAMESPACE="${OLM_CATALOG_NAMESPACE:-openshift-marketplace}"

CSV_TIMEOUT_SECONDS="${CSV_TIMEOUT_SECONDS:-600}"
ROLLOUT_TIMEOUT="${ROLLOUT_TIMEOUT:-5m}"

if [[ -n "${SKIP_OPERATOR_INSTALL:-}" ]]; then
	echo "SKIP_OPERATOR_INSTALL is set, leaving the existing install in place"
	exit 0
fi

if ! command -v oc >/dev/null 2>&1; then
	echo "error: oc not found in PATH" >&2
	exit 1
fi

echo "Ensuring namespace ${NAMESPACE} exists"
oc create namespace "${NAMESPACE}" --dry-run=client -o yaml | oc apply -f -

echo "Removing any existing Subscription from ${NAMESPACE}"
oc delete subscription --all -n "${NAMESPACE}" --ignore-not-found --wait

# Deleting the CSV takes the operator Deployment with it; the new Subscription
# brings both back.
echo "Removing any existing ClusterServiceVersion from ${NAMESPACE}"
oc delete csv --all -n "${NAMESPACE}" --ignore-not-found --wait

# The CSV only supports the AllNamespaces install mode, so the OperatorGroup
# must not set targetNamespaces. An OperatorGroup already in the namespace is
# left alone.
if [[ -z "$(oc get operatorgroup -n "${NAMESPACE}" -o name 2>/dev/null)" ]]; then
	echo "Creating OperatorGroup ${OPERATOR_GROUP}"
	oc apply -f - <<-EOF
		apiVersion: operators.coreos.com/v1
		kind: OperatorGroup
		metadata:
		  name: ${OPERATOR_GROUP}
		  namespace: ${NAMESPACE}
	EOF
else
	echo "Using existing OperatorGroup in ${NAMESPACE}"
fi

echo "Subscribing to ${PACKAGE} from ${CATALOG_SOURCE}, channel ${CHANNEL}"
oc apply -f - <<-EOF
	apiVersion: operators.coreos.com/v1alpha1
	kind: Subscription
	metadata:
	  name: ${SUBSCRIPTION}
	  namespace: ${NAMESPACE}
	spec:
	  name: ${PACKAGE}
	  channel: ${CHANNEL}
	  source: ${CATALOG_SOURCE}
	  sourceNamespace: ${CATALOG_NAMESPACE}
	  installPlanApproval: Automatic
EOF

echo "Waiting for the ClusterServiceVersion to reach the Succeeded phase"
installed_csv=""
phase=""
deadline=$((SECONDS + CSV_TIMEOUT_SECONDS))
while ((SECONDS < deadline)); do
	installed_csv="$(oc get subscription "${SUBSCRIPTION}" -n "${NAMESPACE}" \
		-o jsonpath='{.status.installedCSV}' 2>/dev/null || true)"
	if [[ -n "${installed_csv}" ]]; then
		phase="$(oc get csv "${installed_csv}" -n "${NAMESPACE}" \
			-o jsonpath='{.status.phase}' 2>/dev/null || true)"
		if [[ "${phase}" == "Succeeded" ]]; then
			break
		fi
		if [[ "${phase}" == "Failed" ]]; then
			echo "error: ClusterServiceVersion ${installed_csv} failed" >&2
			oc get csv "${installed_csv}" -n "${NAMESPACE}" -o yaml >&2 || true
			exit 1
		fi
	fi
	sleep 10
done

if [[ "${phase}" != "Succeeded" ]]; then
	echo "error: timed out after ${CSV_TIMEOUT_SECONDS}s waiting for a Succeeded CSV" >&2
	echo "       installedCSV='${installed_csv}' phase='${phase}'" >&2
	oc get subscription "${SUBSCRIPTION}" -n "${NAMESPACE}" -o yaml >&2 || true
	oc get installplan -n "${NAMESPACE}" >&2 || true
	exit 1
fi
echo "Installed ClusterServiceVersion: ${installed_csv}"

echo "Waiting for the operator pod to come up"
oc rollout status "deployment/${DEPLOYMENT}" -n "${NAMESPACE}" --timeout="${ROLLOUT_TIMEOUT}"

echo "Operator installed from catalog ${CATALOG_SOURCE}, channel ${CHANNEL}"
