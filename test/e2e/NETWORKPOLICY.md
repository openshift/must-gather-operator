# MG-368 NetworkPolicy E2E tests

The dedicated NetworkPolicy e2e file (`must_gather_networkpolicy_e2e_test.go`) and `registerNetworkPolicyTests()` hook were removed. Coverage lives in the main suite (`must_gather_operator_test.go`).

## Cases

- **VAP (UPDATE-only):** operator-created `must-gather-default` cannot be mutated (spec or `managed-by` label). Other names and unlabeled same-name objects in a throwaway namespace remain writable. DELETE and CREATE are not matched.
- **Baseline object:** ownerless, `managed-by=must-gather-operator`, pod selector `network-policy=default`, DNS + API (6443) egress.
- **Job labels:** gather Jobs get `must-gather.openshift.io/network-policy=default` and `must-gather.openshift.io/job=<cr>`.
- **Baseline DELETE restore:** deleting `must-gather-default` while a Job is unfinished recreates the same spec.
- **SFTP policy (disconnected skip):** `must-gather-<cr>-sftp` is created with the Job, spec-restored on UPDATE, recreated on DELETE, and garbage-collected when the MustGather is deleted. Invalid SFTP credentials must not create that policy.

Fail-closed conflict with an unlabeled/foreign `must-gather-default` is covered by unit tests (`TestEnsureBaselineNetworkPolicy`), not e2e.
