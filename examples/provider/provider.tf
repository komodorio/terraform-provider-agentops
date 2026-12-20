# Configure the AgentOps provider. The API key and endpoint can also be
# supplied via the AGENTOPS_API_KEY and AGENTOPS_ENDPOINT environment variables.
provider "agentops" {
  # endpoint = "https://kaop.komodor.com" # default; set your own URL for self-hosted
  api_key = var.agentops_api_key
}
