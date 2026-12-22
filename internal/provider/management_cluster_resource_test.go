// Copyright IBM Corp. 2021, 2025
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

const managementClusterName = "agentops_management_cluster.test"

func managementClusterConfig(endpoint, body string) string {
	return mockProviderConfig(endpoint) + "\nresource \"agentops_management_cluster\" \"test\" {\n  name = \"prod-eu\"\n" + body + "\n}\n"
}

func managementClusterAction(action plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(managementClusterName, action)}}
}

func TestAccManagementClusterResource(t *testing.T) {
	mock := newMockServer(t)
	const credential = "key_ci_1_secret"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: managementClusterConfig(mock.URL, `
  description = "production"
  labels      = { env = "prod" }
  namespaces  = ["team-b", "team-a"]`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(managementClusterName, "id"),
					resource.TestCheckResourceAttr(managementClusterName, "namespace_mode", "namespaces"),
					resource.TestCheckResourceAttr(managementClusterName, "namespaces.#", "2"),
					resource.TestCheckResourceAttr(managementClusterName, "labels.env", "prod"),
					resource.TestCheckResourceAttr(managementClusterName, "workloads_module", "true"),
					resource.TestCheckResourceAttr(managementClusterName, "config_module", "false"),
					resource.TestCheckResourceAttr(managementClusterName, "status", "active"),
					resource.TestCheckResourceAttr(managementClusterName, "credential", credential),
				),
			},
			{
				ResourceName:            managementClusterName,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"credential", "credential_hint"},
			},
			// Description cleared, modules flipped and namespaces changed, all in
			// place: a replacement would revoke the key koperator is using.
			{
				Config: managementClusterConfig(mock.URL, `
  labels           = { env = "prod" }
  namespaces       = ["team-a"]
  workloads_module = false
  config_module    = true`),
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(managementClusterName, "description"),
					resource.TestCheckResourceAttr(managementClusterName, "namespaces.#", "1"),
					resource.TestCheckResourceAttr(managementClusterName, "workloads_module", "false"),
					resource.TestCheckResourceAttr(managementClusterName, "config_module", "true"),
					resource.TestCheckResourceAttr(managementClusterName, "credential", credential),
				),
			},
			// A module changed outside Terraform is drift, and is put back.
			{
				PreConfig: func() {
					mock.tune(func(m *mockServer) {
						m.mgmtCls["ci_1"]["modules"] = []any{map[string]any{"name": "config", "granted": false}}
					})
				},
				Config: managementClusterConfig(mock.URL, `
  labels           = { env = "prod" }
  namespaces       = ["team-a"]
  workloads_module = false
  config_module    = true`),
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckResourceAttr(managementClusterName, "config_module", "true"),
			},
			{
				Config: managementClusterConfig(mock.URL, `
  labels     = { env = "staging" }
  namespaces = ["team-a"]`),
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(managementClusterName, "workloads_module", "true"),
			},
		},
	})
}

// TestAccManagementClusterResource_updateAfterImport covers the null credential
// an import leaves: the next in-place update must not leave it unknown.
func TestAccManagementClusterResource_updateAfterImport(t *testing.T) {
	mock := newMockServer(t)
	mock.tune(func(m *mockServer) {
		m.mgmtCls["ci_9"] = map[string]any{
			"deploy_target_id": "ci_9", "name": "prod-eu", "namespace_mode": "cluster", "status": "active",
			"agent_count": 0, "created_at": mockTS, "updated_at": mockTS,
			"modules": []any{map[string]any{"name": "workloads", "granted": true}},
		}
	})

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             managementClusterConfig(mock.URL, `namespace_mode = "cluster"`),
				ResourceName:       managementClusterName,
				ImportState:        true,
				ImportStateId:      "ci_9",
				ImportStatePersist: true,
			},
			{
				Config: managementClusterConfig(mock.URL, `
  namespace_mode = "cluster"
  config_module  = true`),
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(managementClusterName, "id", "ci_9"),
					resource.TestCheckNoResourceAttr(managementClusterName, "credential"),
				),
			},
			{
				Config: managementClusterConfig(mock.URL, `
  namespace_mode      = "cluster"
  config_module       = true
  credential_rotation = "after-import"`),
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckResourceAttr(managementClusterName, "credential", "rotated_1"),
			},
		},
	})
}

// TestAccManagementClusterResource_refusals covers the two answers that must not
// drop a live cluster from state: the feature-gate 404 and the 409 on destroy.
func TestAccManagementClusterResource_refusals(t *testing.T) {
	mock := newMockServer(t)
	config := managementClusterConfig(mock.URL, `namespaces = ["team-a"]`)
	setAgents := func(n int) func() {
		return func() {
			mock.tune(func(m *mockServer) {
				m.mgmtClsDisabled = false
				m.mgmtCls["ci_1"]["agent_count"] = n
			})
		}
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig:   func() { mock.tune(func(m *mockServer) { m.mgmtClsDisabled = true }) },
				Config:      config,
				ExpectError: regexp.MustCompile(`not\s+enabled\s+for\s+this\s+account`),
			},
			{
				PreConfig:   setAgents(1),
				Config:      config,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`are\s+deployed\s+to\s+this`),
			},
			{
				PreConfig:        setAgents(0),
				Config:           config,
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionNoop),
			},
			// A real 404 is a deletion, so the cluster is created again.
			{
				PreConfig:        func() { mock.tune(func(m *mockServer) { delete(m.mgmtCls, "ci_1") }) },
				Config:           config,
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionCreate),
			},
		},
	})
}

func TestAccManagementClusterResource_validation(t *testing.T) {
	mock := newMockServer(t)
	steps := []resource.TestStep{}
	for body, want := range map[string]string{
		``: `Missing namespaces`,
		`namespace_mode = "cluster"
  namespaces = ["a"]`: `Unexpected namespaces`,
		`namespace_mode = "all"`: `Invalid namespace_mode`,
		`namespaces = ["a"]
  labels = { env = "Prod" }`: `Invalid label`,
	} {
		steps = append(steps, resource.TestStep{
			Config: managementClusterConfig(mock.URL, body), PlanOnly: true, ExpectError: regexp.MustCompile(want),
		})
	}
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    steps,
	})
}

// TestAccManagementClusterResource_rotation checks when a key is issued: on a
// changed credential_rotation only, and visibly to whatever reads the key.
func TestAccManagementClusterResource_rotation(t *testing.T) {
	mock := newMockServer(t)
	config := func(extra string) string {
		return managementClusterConfig(mock.URL, "namespaces = [\"team-a\"]\n"+extra) + `
resource "terraform_data" "secret" {
  input = nonsensitive(agentops_management_cluster.test.credential)
}
`
	}
	check := func(key string) resource.TestCheckFunc {
		return resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(managementClusterName, "credential", key),
			resource.TestCheckResourceAttr("terraform_data.secret", "output", key),
		)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config(`credential_rotation = "1"`), Check: check("key_ci_1_secret")},
			{
				Config:           config(`credential_rotation = "2"`),
				ConfigPlanChecks: managementClusterAction(plancheck.ResourceActionUpdate),
				Check:            check("rotated_2"),
			},
			{Config: config("credential_rotation = \"2\"\ndescription = \"x\""), Check: check("rotated_2")},
			{Config: config(``), Check: check("rotated_2")},
		},
	})
}
