resource "agentops_management_cluster" "prod" {
  name        = "prod-eu"
  description = "Production agents, EU"
  namespaces  = ["team-a", "team-b"]

  labels = {
    env = "prod"
  }

  # Also lets the cluster declare agents and other KAOP resources in git.
  config_module = true
}

# Install koperator with the key. The chart reads it from a Secret, and the
# namespaces it manages must already exist.
resource "kubernetes_secret_v1" "koperator" {
  metadata {
    name      = "koperator-credential"
    namespace = "agentops"
  }

  data = {
    key = agentops_management_cluster.prod.credential
  }
}

resource "helm_release" "koperator" {
  name      = "koperator"
  chart     = "oci://ghcr.io/komodorio/charts/koperator"
  namespace = "agentops"

  values = [yamlencode({
    controlPlane = { url = "https://kaop.komodor.com" }
    credential   = { existingSecret = kubernetes_secret_v1.koperator.metadata[0].name }
    namespaces   = agentops_management_cluster.prod.namespaces
  })]
}
