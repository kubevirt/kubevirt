# ClusterProfiler access

ClusterProfiler start, stop, and dump requests require cluster-scoped `list`
permission on the corresponding resources in the `subresources.kubevirt.io` API
group. These endpoints use `GET` without a resource name, which Kubernetes
authorizes with the `list` verb. KubeVirt does not create a role or bind it to
users by default.

A cluster administrator can save the following as `cluster-profiler-role.yaml` to
grant all three operations. Remove the matching entries from `resources` to
grant only the operations that a user or group needs.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kubevirt-cluster-profiler
rules:
- apiGroups:
  - subresources.kubevirt.io
  resources:
  - start-cluster-profiler
  - stop-cluster-profiler
  - dump-cluster-profiler
  verbs:
  - list
```

Apply the role:

```bash
kubectl apply -f cluster-profiler-role.yaml
```

To grant the role to a group, create a ClusterRoleBinding. Replace
`platform-profilers` with the group that should use ClusterProfiler:

```bash
kubectl create clusterrolebinding platform-profilers \
  --clusterrole=kubevirt-cluster-profiler \
  --group=platform-profilers
```

The role itself does not grant access until it is bound to a user or group.
To use these endpoints, set `spec.configuration.developerConfiguration.clusterProfiler`
to `true` in the KubeVirt custom resource.
