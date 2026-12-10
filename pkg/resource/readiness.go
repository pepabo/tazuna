package resource

import (
	"github.com/cockroachdb/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	deploymentGK  = schema.GroupKind{Group: "apps", Kind: "Deployment"}
	statefulSetGK = schema.GroupKind{Group: "apps", Kind: "StatefulSet"}
	daemonSetGK   = schema.GroupKind{Group: "apps", Kind: "DaemonSet"}
	podGK         = schema.GroupKind{Group: "", Kind: "Pod"}
	jobGK         = schema.GroupKind{Group: "batch", Kind: "Job"}
	crdGK         = schema.GroupKind{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}
	pvcGK         = schema.GroupKind{Group: "", Kind: "PersistentVolumeClaim"}
)

// IsReady は unstructured 化されたオブジェクトの Ready 状態を判定する。
// 個別に判定する Kind: Deployment, StatefulSet, DaemonSet, Pod, Job, CustomResourceDefinition,
// PersistentVolumeClaim。判定は Kind 名だけでなく group も見る (他 group の同名 Kind の CR を誤判定しないため)。
// 上記以外 (Custom Resource を含む) は IsGenericReady で kstatus 互換の汎用判定をする。
// status を持たない ConfigMap / Secret / Service 等は、これまでどおり即 Ready になる。
// Failed の Job、Lost の PVC、Stalled な汎用リソースは、待っても Ready にならないためエラーを返す。
func IsReady(obj *unstructured.Unstructured) (bool, error) {
	if obj == nil {
		return false, nil
	}
	switch obj.GroupVersionKind().GroupKind() {
	case deploymentGK:
		return IsDeploymentReady(obj)
	case statefulSetGK:
		return IsStatefulSetReady(obj)
	case daemonSetGK:
		return IsDaemonSetReady(obj)
	case podGK:
		return IsPodReady(obj)
	case jobGK:
		return IsJobReady(obj)
	case crdGK:
		return IsCRDReady(obj)
	case pvcGK:
		return IsPVCReady(obj)
	default:
		return IsGenericReady(obj)
	}
}

// observedGenerationCurrent はコントローラが最新の spec を観測済みかどうかを返す。
// metadata.generation が無い場合は判定できないため true を返す。
func observedGenerationCurrent(u *unstructured.Unstructured) bool {
	generation := u.GetGeneration()
	if generation == 0 {
		return true
	}
	observed, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return observed >= generation
}

// desiredReplicas は spec.replicas を返す。欠落時は API のデフォルトである 1 を返す。
func desiredReplicas(u *unstructured.Unstructured) int64 {
	replicas, found, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
	if !found {
		return 1
	}
	return replicas
}

// findCondition は status.conditions から type が一致する condition を探す。
func findCondition(u *unstructured.Unstructured, condType string) (status, reason, message string, found bool) {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conditions {
		condition, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if condition["type"] != condType {
			continue
		}
		status, _ = condition["status"].(string)
		reason, _ = condition["reason"].(string)
		message, _ = condition["message"].(string)
		return status, reason, message, true
	}
	return "", "", "", false
}

// IsDeploymentReady は Deployment が Ready かどうかを確認します。
// `kubectl rollout status` と同様に、最新世代を観測済みで、全 replica が更新済みかつ
// available であり、旧 replica が残っていないことを条件にする。
// spec.replicas: 0 の場合も、旧 Pod が消えるまでは Ready にしない。
func IsDeploymentReady(u *unstructured.Unstructured) (bool, error) {
	if !observedGenerationCurrent(u) {
		return false, nil
	}
	desired := desiredReplicas(u)

	replicas, _, _ := unstructured.NestedInt64(u.Object, "status", "replicas")
	updatedReplicas, _, _ := unstructured.NestedInt64(u.Object, "status", "updatedReplicas")
	readyReplicas, _, _ := unstructured.NestedInt64(u.Object, "status", "readyReplicas")
	availableReplicas, _, _ := unstructured.NestedInt64(u.Object, "status", "availableReplicas")

	return updatedReplicas == desired &&
		replicas == desired &&
		readyReplicas == desired &&
		availableReplicas == desired, nil
}

// IsStatefulSetReady は StatefulSet が Ready かどうかを確認します。
// 最新世代を観測済みで、全 replica が Ready であることに加え、
// RollingUpdate の場合は更新が完了していることを条件にする。
//   - updateStrategy.type == OnDelete: Pod の更新は手動なので更新完了は待たない
//   - rollingUpdate.partition > 0: partition 以上の ordinal が更新されていれば完了
//   - それ以外: 全 replica が更新済みで currentRevision == updateRevision
func IsStatefulSetReady(u *unstructured.Unstructured) (bool, error) {
	if !observedGenerationCurrent(u) {
		return false, nil
	}
	desired := desiredReplicas(u)

	replicas, _, _ := unstructured.NestedInt64(u.Object, "status", "replicas")
	readyReplicas, _, _ := unstructured.NestedInt64(u.Object, "status", "readyReplicas")
	if replicas != desired || readyReplicas != desired {
		return false, nil
	}

	strategy, _, _ := unstructured.NestedString(u.Object, "spec", "updateStrategy", "type")
	if strategy == "OnDelete" {
		return true, nil
	}

	updatedReplicas, _, _ := unstructured.NestedInt64(u.Object, "status", "updatedReplicas")
	partition, _, _ := unstructured.NestedInt64(u.Object, "spec", "updateStrategy", "rollingUpdate", "partition")
	if partition > 0 {
		return updatedReplicas >= desired-partition, nil
	}
	if updatedReplicas != desired {
		return false, nil
	}

	updateRevision, _, _ := unstructured.NestedString(u.Object, "status", "updateRevision")
	currentRevision, _, _ := unstructured.NestedString(u.Object, "status", "currentRevision")
	return updateRevision == "" || currentRevision == updateRevision, nil
}

// IsDaemonSetReady は DaemonSet が Ready かどうかを確認します。
// 最新世代を観測済みで、スケジュール対象の全ノードで Pod が Ready かつ available であることを
// 条件にする。OnDelete 以外では全ノードの Pod が更新済みであることも求める。
// スケジュール対象ノードが 0 (desiredNumberScheduled == 0) の場合は待つものが無いので Ready。
func IsDaemonSetReady(u *unstructured.Unstructured) (bool, error) {
	if !observedGenerationCurrent(u) {
		return false, nil
	}

	desired, _, _ := unstructured.NestedInt64(u.Object, "status", "desiredNumberScheduled")
	numberReady, _, _ := unstructured.NestedInt64(u.Object, "status", "numberReady")
	numberAvailable, _, _ := unstructured.NestedInt64(u.Object, "status", "numberAvailable")
	if numberReady != desired || numberAvailable != desired {
		return false, nil
	}

	strategy, _, _ := unstructured.NestedString(u.Object, "spec", "updateStrategy", "type")
	if strategy == "OnDelete" {
		return true, nil
	}
	updated, _, _ := unstructured.NestedInt64(u.Object, "status", "updatedNumberScheduled")
	return updated == desired, nil
}

// IsPodReady は Pod が Ready かどうかを確認します。
func IsPodReady(u *unstructured.Unstructured) (bool, error) {
	phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
	if phase != "Running" {
		return false, nil
	}

	status, _, _, found := findCondition(u, "Ready")
	return found && status == "True", nil
}

// IsJobReady は Job が完了したかどうかを確認します。
// Complete condition が True なら Ready。Failed condition が True の場合は
// 待っても完了しないため、reason / message を含めたエラーを返す。
func IsJobReady(u *unstructured.Unstructured) (bool, error) {
	if status, reason, message, found := findCondition(u, "Failed"); found && status == "True" {
		return false, errors.Errorf("job %s/%s failed: reason=%s message=%s", u.GetNamespace(), u.GetName(), reason, message)
	}
	status, _, _, found := findCondition(u, "Complete")
	return found && status == "True", nil
}

// IsCRDReady は CustomResourceDefinition が Established かどうかを確認します。
// Established になる前に CR を適用すると失敗するため、CRD の後続を待たせるのに使う。
func IsCRDReady(u *unstructured.Unstructured) (bool, error) {
	status, _, _, found := findCondition(u, "Established")
	return found && status == "True", nil
}

// IsPVCReady は PersistentVolumeClaim が Bound かどうかを確認します。
// Lost (Bind 先の PersistentVolume が消えた) は待っても Bound に戻らないため、エラーを返す。
// StorageClass が WaitForFirstConsumer の場合、PVC を使う Pod ができるまで Bound にならない点に注意。
func IsPVCReady(u *unstructured.Unstructured) (bool, error) {
	phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
	switch phase {
	case "Bound":
		return true, nil
	case "Lost":
		return false, errors.Errorf("persistentvolumeclaim %s/%s is lost: its bound persistent volume no longer exists", u.GetNamespace(), u.GetName())
	default:
		return false, nil
	}
}

// IsGenericReady は個別の判定を持たないリソース (Custom Resource など) の Ready 状態を、
// kstatus の汎用ルールと同じ順で判定します。
//  1. status.observedGeneration があり、metadata.generation より古い: Ready でない
//  2. Stalled condition が True: 待っても進まないためエラー
//  3. Reconciling condition が True: Ready でない
//  4. Ready condition がある: その status が True なら Ready
//  5. どれも無い: Ready (status を持たない ConfigMap / Secret / Service など)
//
// observedGeneration を持たないリソースは、コントローラが観測済みかどうかを判定できないため 1 は見ない。
func IsGenericReady(u *unstructured.Unstructured) (bool, error) {
	if observed, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration"); found && observed < u.GetGeneration() {
		return false, nil
	}
	if status, reason, message, found := findCondition(u, "Stalled"); found && status == "True" {
		gvk := u.GroupVersionKind()
		return false, errors.Errorf("%s %s/%s is stalled: reason=%s message=%s", gvk.Kind, u.GetNamespace(), u.GetName(), reason, message)
	}
	if status, _, _, found := findCondition(u, "Reconciling"); found && status == "True" {
		return false, nil
	}
	if status, _, _, found := findCondition(u, "Ready"); found {
		return status == "True", nil
	}
	return true, nil
}
