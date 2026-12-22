# Management clusters are imported by the ID in their KAOP page URL.
#
# WARNING: `credential` is null after an import. If a Kubernetes Secret in your
# configuration reads it, set `credential_rotation` before the next apply, or
# that apply can replace koperator's working key with an empty value.
terraform import agentops_management_cluster.prod <management_cluster_id>
