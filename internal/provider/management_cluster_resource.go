// Copyright IBM Corp. 2021, 2025
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/komodorio/terraform-provider-agentops/internal/client"
	"github.com/komodorio/terraform-provider-agentops/internal/client/gen"
)

var (
	_ resource.Resource                   = &managementClusterResource{}
	_ resource.ResourceWithConfigure      = &managementClusterResource{}
	_ resource.ResourceWithImportState    = &managementClusterResource{}
	_ resource.ResourceWithModifyPlan     = &managementClusterResource{}
	_ resource.ResourceWithValidateConfig = &managementClusterResource{}
)

// The API calls a management cluster an agent deploy target. The vendored spec
// does not carry these routes yet, hence client.JSON and the types below. A
// deploy target is also a cluster install under the same id, which is where its
// description and module grants are updated.
const (
	managementClustersPath = "/api/v1/agent-deploy-targets"
	clusterInstallsPath    = "/api/v1/iac-cluster-installs"

	namespaceModeNamespaces = "namespaces"
	namespaceModeCluster    = "cluster"

	moduleWorkloads = "workloads"
	moduleConfig    = "config"
)

type managementClusterCreateRequest struct {
	Name             string             `json:"name"`
	Description      *string            `json:"description,omitempty"`
	Labels           *map[string]string `json:"labels,omitempty"`
	NamespaceMode    string             `json:"namespace_mode"`
	Namespaces       []string           `json:"namespaces,omitempty"`
	DeniedNamespaces []string           `json:"denied_namespaces,omitempty"`
	Modules          string             `json:"modules"`
	ConfigModule     bool               `json:"config_module"`
}

type managementClusterCreated struct {
	DeployTarget managementClusterDetail      `json:"deploy_target"`
	Credential   gen.ClusterInstallCredential `json:"credential"`
}

type managementClusterDetail struct {
	ID               string            `json:"deploy_target_id"`
	Name             string            `json:"name"`
	Description      *string           `json:"description"`
	Labels           map[string]string `json:"labels"`
	NamespaceMode    string            `json:"namespace_mode"`
	Namespaces       []string          `json:"namespaces"`
	DeniedNamespaces []string          `json:"denied_namespaces"`
	Status           string            `json:"status"`
	CreatedAt        string            `json:"created_at"`
	Modules          []struct {
		Name    string `json:"name"`
		Granted bool   `json:"granted"`
	} `json:"modules"`
}

func (d *managementClusterDetail) granted(module string) bool {
	for _, m := range d.Modules {
		if m.Name == module {
			return m.Granted
		}
	}
	return false
}

func NewManagementClusterResource() resource.Resource {
	return &managementClusterResource{}
}

type managementClusterResource struct {
	client *client.Client
}

type managementClusterResourceModel struct {
	ID               types.String `tfsdk:"id"`
	Name             types.String `tfsdk:"name"`
	Description      types.String `tfsdk:"description"`
	Labels           types.Map    `tfsdk:"labels"`
	NamespaceMode    types.String `tfsdk:"namespace_mode"`
	Namespaces       types.Set    `tfsdk:"namespaces"`
	DeniedNamespaces types.Set    `tfsdk:"denied_namespaces"`
	WorkloadsModule  types.Bool   `tfsdk:"workloads_module"`
	ConfigModule     types.Bool   `tfsdk:"config_module"`
	Rotation         types.String `tfsdk:"credential_rotation"`
	Credential       types.String `tfsdk:"credential"`
	CredentialHint   types.String `tfsdk:"credential_hint"`
	Status           types.String `tfsdk:"status"`
	CreatedAt        types.String `tfsdk:"created_at"`
}

// rotates reports whether moving from state to m asks for a new key. Removing
// credential_rotation does not.
func (m *managementClusterResourceModel) rotates(state *managementClusterResourceModel) bool {
	return !m.Rotation.IsNull() && !m.Rotation.Equal(state.Rotation)
}

func (r *managementClusterResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_management_cluster"
}

func (r *managementClusterResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	const reported = " KAOP takes this at creation only; afterwards koperator reports it from its own Helm values. " +
		"A later change is recorded in state without calling the API, so pass the same value to the koperator " +
		"release. Changes made outside Terraform are not detected."

	resp.Schema = schema.Schema{
		MarkdownDescription: "A KAOP management cluster: a Kubernetes cluster where koperator runs and deploys, " +
			"scales or configures agents. Creating this resource registers the cluster and returns the install key " +
			"(`credential`) koperator authenticates with; install the koperator Helm chart separately.\n\n" +
			"Destroying it revokes the key and releases the resources the cluster declared. KAOP refuses while " +
			"agents are still deployed to the cluster: delete or move them first.\n\n" +
			"~> **Importing:** KAOP never returns an existing key, so `credential` is null after an import. If a " +
			"Kubernetes Secret in your configuration reads it, the next apply can overwrite the key koperator is " +
			"using with an empty value and disconnect it. Set `credential_rotation` in the first apply after the " +
			"import to issue a key Terraform knows; koperator's current key keeps working until it uses the new one.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Management cluster identifier.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Management cluster name, unique in the account. Changing it forces a new management cluster.",
				Required:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Free-form description. Removing it from config clears the stored description.",
				Optional:            true,
			},
			"labels": schema.MapAttribute{
				MarkdownDescription: "Labels, such as `env` and `team`, that label-scoped grants select on. Must be " +
					"lowercase. Changing them forces a new management cluster.",
				ElementType:   types.StringType,
				Optional:      true,
				PlanModifiers: []planmodifier.Map{mapplanmodifier.RequiresReplace()},
			},
			"namespace_mode": schema.StringAttribute{
				MarkdownDescription: "`namespaces` (default) manages only the listed `namespaces`; `cluster` manages every " +
					"namespace that is not denied." + reported,
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(namespaceModeNamespaces),
			},
			"namespaces": schema.SetAttribute{
				MarkdownDescription: "Namespaces koperator manages. Required in `namespaces` mode, not allowed in `cluster` mode." + reported,
				ElementType:         types.StringType,
				Optional:            true,
			},
			"denied_namespaces": schema.SetAttribute{
				MarkdownDescription: "Namespaces koperator never manages, besides the ones it always denies." + reported,
				ElementType:         types.StringType,
				Optional:            true,
			},
			"workloads_module": schema.BoolAttribute{
				MarkdownDescription: "Whether koperator may deploy agents to this cluster. Defaults to `true`. When " +
					"`false`, the cluster only scales Deployments that another tool deploys.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
			},
			"config_module": schema.BoolAttribute{
				MarkdownDescription: "Whether koperator may manage KAOP resources declared as Kubernetes manifests in this " +
					"cluster. Defaults to `false`. Together with `workloads_module`, it is required to declare agents in git.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"credential_rotation": schema.StringAttribute{
				MarkdownDescription: "Any value, such as a date. Setting or changing it on an existing cluster issues a new " +
					"`credential` in place; removing it does nothing. The old key keeps working until koperator first uses " +
					"the new one, or for 24 hours. Let koperator pick up the new key before rotating again: a second " +
					"rotation revokes the older key at once.",
				Optional: true,
			},
			"credential": schema.StringAttribute{
				MarkdownDescription: "Install key for koperator, returned only at creation and by `credential_rotation`. " +
					"Null after an import. A key rotated outside Terraform is not picked up.",
				Computed:      true,
				Sensitive:     true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"credential_hint": schema.StringAttribute{
				MarkdownDescription: "Safe-to-display hint for the credential. Null after an import.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "`active` or `paused`. Pausing is an incident control and is not managed here.",
				Computed:            true,
			},
			"created_at": schema.StringAttribute{
				MarkdownDescription: "Creation timestamp.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *managementClusterResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = clientFromProviderData(req.ProviderData, &resp.Diagnostics)
}

// ValidateConfig checks the namespace scope here because an update to it never
// reaches the API, and label case because the API lowercases labels on write,
// which Terraform would reject as an inconsistent result.
func (r *managementClusterResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config managementClusterResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !config.NamespaceMode.IsUnknown() && !config.Namespaces.IsUnknown() {
		listed := len(config.Namespaces.Elements()) > 0
		switch mode := config.NamespaceMode.ValueString(); mode {
		case "", namespaceModeNamespaces:
			if !listed {
				resp.Diagnostics.AddAttributeError(path.Root("namespaces"), "Missing namespaces",
					"List at least one namespace, or set namespace_mode = \"cluster\" to manage every namespace that is not denied.")
			}
		case namespaceModeCluster:
			if listed {
				resp.Diagnostics.AddAttributeError(path.Root("namespaces"), "Unexpected namespaces",
					"namespaces must be empty when namespace_mode is \"cluster\".")
			}
		default:
			resp.Diagnostics.AddAttributeError(path.Root("namespace_mode"), "Invalid namespace_mode",
				"Must be \"namespaces\" or \"cluster\", got \""+mode+"\".")
		}
	}

	for key, value := range config.Labels.Elements() {
		label, ok := value.(types.String)
		if !ok || label.IsUnknown() {
			continue
		}
		for _, s := range []string{key, label.ValueString()} {
			if s == "" || s != strings.ToLower(strings.TrimSpace(s)) {
				resp.Diagnostics.AddAttributeError(path.Root("labels").AtMapKey(key), "Invalid label",
					"Label keys and values must be non-empty, lowercase and without surrounding spaces.")
				break
			}
		}
	}
}

// ModifyPlan marks the key as changing when a rotation is due, so whatever reads
// it, such as a Kubernetes Secret, is updated in the same apply.
func (r *managementClusterResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state managementClusterResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !plan.rotates(&state) {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("credential"), types.StringUnknown())...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("credential_hint"), types.StringUnknown())...)
}

func (r *managementClusterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan managementClusterResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	body := managementClusterCreateRequest{
		Name:          plan.Name.ValueString(),
		Description:   stringToPtr(plan.Description),
		NamespaceMode: plan.NamespaceMode.ValueString(),
		Modules:       "workloads_and_autoscaling",
		ConfigModule:  plan.ConfigModule.ValueBool(),
	}
	if !plan.WorkloadsModule.ValueBool() {
		body.Modules = "autoscaling_only"
	}
	resp.Diagnostics.Append(stringMapToPtr(ctx, plan.Labels, &body.Labels)...)
	resp.Diagnostics.Append(plan.Namespaces.ElementsAs(ctx, &body.Namespaces, false)...)
	resp.Diagnostics.Append(plan.DeniedNamespaces.ElementsAs(ctx, &body.DeniedNamespaces, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var created managementClusterCreated
	if err := r.client.JSON(ctx, http.MethodPost, managementClustersPath, body, &created); err != nil {
		resp.Diagnostics.AddError("Error creating management cluster", err.Error())
		return
	}

	plan.Credential = types.StringValue(created.Credential.Credential)
	plan.CredentialHint = types.StringValue(created.Credential.Hint)
	resp.Diagnostics.Append(managementClusterApplyDetail(ctx, &plan, &created.DeployTarget)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *managementClusterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state managementClusterResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	detail, err := r.get(ctx, state.ID.ValueString())
	if managementClusterGone(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Error reading management cluster", err.Error())
		return
	}

	// Only an import has no namespace_mode. Otherwise the namespace scope stays as
	// configured: koperator reports it late, and from Helm values this resource
	// cannot change, so refreshing it would plan a diff no apply can settle.
	if state.NamespaceMode.IsNull() {
		state.NamespaceMode = types.StringValue(detail.NamespaceMode)
		var diags diag.Diagnostics
		state.Namespaces, diags = managementClusterSet(ctx, detail.Namespaces)
		resp.Diagnostics.Append(diags...)
		state.DeniedNamespaces, diags = managementClusterSet(ctx, detail.DeniedNamespaces)
		resp.Diagnostics.Append(diags...)
	}
	resp.Diagnostics.Append(managementClusterApplyDetail(ctx, &state, detail)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *managementClusterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state managementClusterResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	if !plan.Description.Equal(state.Description) {
		// An omitted description is left alone, so clearing it takes an explicit "".
		description := plan.Description.ValueString()
		if _, err := client.Do(r.client.Gen.IacClusterInstallsUpdateInstallEndpoint(ctx, id,
			gen.UpdateClusterInstallRequest{Description: &description})); err != nil {
			resp.Diagnostics.AddError("Error updating management cluster", err.Error())
			return
		}
	}
	for _, m := range []struct {
		name        string
		plan, state types.Bool
	}{
		{moduleWorkloads, plan.WorkloadsModule, state.WorkloadsModule},
		{moduleConfig, plan.ConfigModule, state.ConfigModule},
	} {
		if m.plan.Equal(m.state) {
			continue
		}
		if err := r.client.JSON(ctx, http.MethodPut, clusterInstallsPath+"/"+url.PathEscape(id)+"/modules/"+m.name,
			map[string]bool{"granted": m.plan.ValueBool()}, nil); err != nil {
			resp.Diagnostics.AddError("Error updating the "+m.name+" module of the management cluster", err.Error())
			return
		}
	}

	detail, err := r.get(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError("Error reading management cluster", err.Error())
		return
	}
	resp.Diagnostics.Append(managementClusterApplyDetail(ctx, &plan, detail)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Last, so that no later failure can lose a key that is only returned once.
	plan.Credential, plan.CredentialHint = state.Credential, state.CredentialHint
	if plan.rotates(&state) {
		var rotated gen.ClusterInstallCredential
		if err := r.client.JSON(ctx, http.MethodPost, managementClusterPath(id)+"/credential", nil, &rotated); err != nil {
			resp.Diagnostics.AddError("Error rotating the management cluster credential", err.Error())
			return
		}
		plan.Credential = types.StringValue(rotated.Credential)
		plan.CredentialHint = types.StringValue(rotated.Hint)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *managementClusterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state managementClusterResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	err := r.client.JSON(ctx, http.MethodDelete, managementClusterPath(state.ID.ValueString()), nil, nil)
	if err != nil && !managementClusterGone(err) {
		resp.Diagnostics.AddError("Error deleting management cluster", err.Error())
	}
}

func (r *managementClusterResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func (r *managementClusterResource) get(ctx context.Context, id string) (*managementClusterDetail, error) {
	var detail managementClusterDetail
	if err := r.client.JSON(ctx, http.MethodGet, managementClusterPath(id), nil, &detail); err != nil {
		return nil, err
	}
	return &detail, nil
}

func managementClusterPath(id string) string {
	return managementClustersPath + "/" + url.PathEscape(id)
}

// managementClusterGone reports whether err means the cluster no longer exists.
// These routes also answer 404 when management clusters are turned off for the
// account; reading that as "gone" would drop a live cluster from state.
func managementClusterGone(err error) bool {
	var apiErr *client.APIError
	return client.IsNotFound(err) && errors.As(err, &apiErr) && !strings.Contains(apiErr.Body, "not enabled")
}

func managementClusterSet(ctx context.Context, values []string) (types.Set, diag.Diagnostics) {
	if len(values) == 0 {
		return types.SetNull(types.StringType), nil
	}
	return types.SetValueFrom(ctx, types.StringType, values)
}

// managementClusterApplyDetail copies the fields KAOP is authoritative for. The
// namespace scope is not among them; see Read.
func managementClusterApplyDetail(ctx context.Context, m *managementClusterResourceModel, detail *managementClusterDetail) diag.Diagnostics {
	labels, diags := stringMapValue(ctx, &detail.Labels)

	m.ID = types.StringValue(detail.ID)
	m.Name = types.StringValue(detail.Name)
	m.Description = outpostKeepConfiguredString(m.Description, ptrToString(detail.Description))
	m.Labels = outpostKeepConfiguredMap(m.Labels, labels)
	m.WorkloadsModule = types.BoolValue(detail.granted(moduleWorkloads))
	m.ConfigModule = types.BoolValue(detail.granted(moduleConfig))
	m.Status = types.StringValue(detail.Status)
	m.CreatedAt = types.StringValue(detail.CreatedAt)
	return diags
}
