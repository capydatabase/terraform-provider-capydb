package provider

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/capydatabase/terraform-provider-capydb/internal/capydb"
)

// defaultJobTimeout bounds async provision/delete job waits unless overridden
// via the timeouts block.
const defaultJobTimeout = 20 * time.Minute

var (
	_ resource.Resource                = (*projectResource)(nil)
	_ resource.ResourceWithConfigure   = (*projectResource)(nil)
	_ resource.ResourceWithImportState = (*projectResource)(nil)
)

// NewProjectResource creates the capydb_project resource.
func NewProjectResource() resource.Resource {
	return &projectResource{}
}

type projectResource struct {
	client *capydb.Client
}

type projectModel struct {
	ID                types.String   `tfsdk:"id"`
	Name              types.String   `tfsdk:"name"`
	Region            types.String   `tfsdk:"region"`
	Environment       types.String   `tfsdk:"environment"`
	AlwaysOn          types.Bool     `tfsdk:"always_on"`
	PostgresVersion   types.String   `tfsdk:"postgres_version"`
	PostgresChannel   types.String   `tfsdk:"postgres_channel"`
	PostgresWarning   types.String   `tfsdk:"postgres_warning"`
	Slug              types.String   `tfsdk:"slug"`
	Plan              types.String   `tfsdk:"plan"`
	PrimaryInstanceID types.String   `tfsdk:"primary_instance_id"`
	State             types.String   `tfsdk:"state"`
	OrganizationID    types.String   `tfsdk:"organization_id"`
	DatabaseName      types.String   `tfsdk:"database_name"`
	Timeouts          timeouts.Value `tfsdk:"timeouts"`
}

func (m *projectModel) fill(project capydb.Project) {
	m.ID = types.StringValue(project.ID)
	m.Name = types.StringValue(project.Name)
	m.Region = types.StringValue(project.Region)
	m.Environment = types.StringValue(project.Environment)
	m.AlwaysOn = types.BoolValue(project.AlwaysOn)
	// Empty while the database is still provisioning; the post-provision read
	// fills the real major so the attribute is stable in state.
	if project.PostgresVersion != "" {
		m.PostgresVersion = types.StringValue(project.PostgresVersion)
	}
	m.PostgresChannel = optionalString(project.PostgresChannel)
	m.PostgresWarning = optionalString(project.PostgresWarning)
	m.Slug = types.StringValue(project.Slug)
	m.Plan = types.StringValue(project.Plan)
	m.PrimaryInstanceID = types.StringValue(project.PrimaryInstanceID)
	m.State = types.StringValue(project.State)
	m.OrganizationID = types.StringValue(project.OrganizationID)
	m.DatabaseName = types.StringValue(project.DatabaseName)
}

func (r *projectResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_project"
}

func (r *projectResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A CapyDB project (a dedicated Postgres database cell). Provisioning and deletion run as " +
			"asynchronous jobs which this resource waits on. The project plan is derived from the organization's " +
			"billing state and cannot be configured here.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "Project id.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				Required: true,
				Description: "Project name. The CapyDB API does not support renaming projects, so changing the " +
					"name forces a replacement.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"region": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Region id to place the project in (see the `capydb_regions` data source). Omit to " +
					"let CapyDB pick. Changing it forces a replacement. The retired name `hel1` is refused; " +
					"write `eu-north-1`.",
				Validators: []validator.String{
					retiredRegionName{},
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIf(regionChangeRequiresReplace,
						"Changing the region forces a replacement.",
						"Changing the region forces a replacement."),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"environment": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "Environment label, either `production` or `non_production`. Updatable in place.",
				Validators: []validator.String{
					stringvalidator.OneOf("production", "non_production"),
				},
			},
			"always_on": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Whether the database is exempt from pausing when idle. Defaults to `true` for " +
					"`production` and `false` for `non_production`; changing the environment without setting " +
					"this re-derives it. `true` needs the Ship or Business plan; on Vibe the default is always `false`. " +
					"Updatable in place.",
			},
			"postgres_version": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Postgres major version for the database (`16`, `17`, `18`, or `19`). Omit for the " +
					"platform default (see the `capydb_postgres_versions` data source). " +
					"Set on create only: a different value on an existing project is a plan error, never a replacement " +
					"of the database. Upgrade with `capydb upgrade major`, then set the new major here.",
				Validators: []validator.String{
					stringvalidator.OneOf("16", "17", "18", "19"),
				},
				PlanModifiers: []planmodifier.String{
					postgresVersionUnchanged{},
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"postgres_channel": schema.StringAttribute{
				Computed: true,
				Description: "Release channel of the database's Postgres major: `previous` (oldest generally " +
					"available major), `stable` (proven GA majors, including the default), `current` (newest GA " +
					"major) or `beta` (upstream pre-release). Read from the API on every refresh, so it follows a major upgrade or a " +
					"re-classification of the major. Null while the database is still provisioning.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"postgres_warning": schema.StringAttribute{
				Computed: true,
				Description: "What CapyDB does not guarantee for this database, set only when its Postgres major " +
					"is not production ready (the beta channel). Null otherwise.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"slug": schema.StringAttribute{
				Computed:    true,
				Description: "URL-safe project slug derived from the name.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"plan": schema.StringAttribute{
				Computed: true,
				Description: "Project plan (e.g. `vibe`, `ship`, `business`). Derived from the organization's " +
					"billing state; never configurable.",
			},
			"primary_instance_id": schema.StringAttribute{
				Computed:    true,
				Description: "Identifier of the database cell the project runs in.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"state": schema.StringAttribute{
				Computed:    true,
				Description: "Lifecycle state of the project.",
			},
			"organization_id": schema.StringAttribute{
				Computed:    true,
				Description: "Owning organization id.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"database_name": schema.StringAttribute{
				Computed:    true,
				Description: "Name of the underlying Postgres database.",
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{
				Create:            true,
				Delete:            true,
				CreateDescription: "Bound on waiting for the asynchronous provision job. Defaults to 20m.",
				DeleteDescription: "Bound on waiting for the asynchronous deletion job. Defaults to 20m.",
			}),
		},
	}
}

func (r *projectResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = resourceClient(req, resp)
}

func (r *projectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan projectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	createTimeout, diags := plan.Timeouts.Create(ctx, defaultJobTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	request := capydb.CreateProjectRequest{
		Name:            plan.Name.ValueString(),
		Region:          plan.Region.ValueString(),
		Environment:     plan.Environment.ValueString(),
		PostgresVersion: plan.PostgresVersion.ValueString(),
	}

	project, job, err := r.client.CreateProject(ctx, request)
	if err != nil {
		resp.Diagnostics.AddError("Error creating CapyDB project", err.Error())
		return
	}

	tflog.Info(ctx, "created capydb project, waiting for provision job", map[string]any{
		"project_id": project.ID,
		"job_id":     job.ID,
	})

	// Persist the id immediately so a failed wait still leaves a trackable
	// resource in state instead of an orphaned project.
	plan.fill(project)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	waitCtx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()
	if _, err := r.client.WaitForJob(waitCtx, job.ID); err != nil {
		resp.Diagnostics.AddError(
			"CapyDB project provisioning did not complete",
			fmt.Sprintf("Project %s was created but the provision job did not complete: %s. "+
				"The project remains in state; re-run terraform apply or inspect the job in the dashboard.", project.ID, err),
		)
		return
	}

	provisioned, err := r.client.GetProject(ctx, project.ID)
	if err != nil {
		resp.Diagnostics.AddError("Error reading CapyDB project after provisioning", err.Error())
		return
	}

	plan.fill(provisioned)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *projectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state projectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	project, err := r.client.GetProject(ctx, state.ID.ValueString())
	if err != nil {
		if capydb.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Error reading CapyDB project", err.Error())
		return
	}

	state.fill(project)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *projectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state projectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Environment and always_on are the in-place updatable attributes (PATCH
	// /v1/projects/{id}). They are sent together: the control plane re-derives
	// always_on from a changed environment unless told otherwise, so a config
	// that pins always_on keeps its value across an environment change.
	update := capydb.UpdateProjectRequest{}
	if !plan.Environment.IsNull() && !plan.Environment.IsUnknown() &&
		plan.Environment.ValueString() != state.Environment.ValueString() {
		environment := plan.Environment.ValueString()
		update.Environment = &environment
	}
	if !plan.AlwaysOn.IsNull() && !plan.AlwaysOn.IsUnknown() &&
		(update.Environment != nil || plan.AlwaysOn.ValueBool() != state.AlwaysOn.ValueBool()) {
		alwaysOn := plan.AlwaysOn.ValueBool()
		update.AlwaysOn = &alwaysOn
	}
	if update.Environment != nil || update.AlwaysOn != nil {
		project, err := r.client.UpdateProject(ctx, state.ID.ValueString(), update)
		if err != nil {
			resp.Diagnostics.AddError("Error updating CapyDB project", err.Error())
			return
		}
		plan.fill(project)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}

	project, err := r.client.GetProject(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Error reading CapyDB project during update", err.Error())
		return
	}
	plan.fill(project)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *projectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state projectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	deleteTimeout, diags := state.Timeouts.Delete(ctx, defaultJobTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Deleting a production project takes an approval a person created in the
	// dashboard; Terraform's plan/apply confirmation is not one, because the
	// control plane will not let the API key approve its own delete.
	approvalToken := strings.TrimSpace(os.Getenv("CAPYDB_APPROVAL_TOKEN"))
	if state.Environment.ValueString() == "production" && approvalToken == "" {
		resp.Diagnostics.AddError(
			"Deleting a production project needs an approval",
			fmt.Sprintf("Project %s is a production project. An organization admin creates a delete approval on the project's settings page in the CapyDB dashboard; "+
				"set it as CAPYDB_APPROVAL_TOKEN and run apply again within 10 minutes. Nothing was deleted.", state.ID.ValueString()),
		)
		return
	}

	job, err := r.client.DeleteProject(ctx, state.ID.ValueString(), approvalToken)
	if err != nil {
		if capydb.IsNotFound(err) {
			return
		}
		resp.Diagnostics.AddError("Error deleting CapyDB project", err.Error())
		return
	}

	waitCtx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()
	if _, err := r.client.WaitForJob(waitCtx, job.ID); err != nil {
		resp.Diagnostics.AddError(
			"CapyDB project deletion did not complete",
			fmt.Sprintf("The deletion job for project %s did not complete: %s", state.ID.ValueString(), err),
		)
	}
}

func (r *projectResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// retiredRegionNames maps the region names the control plane accepted before
// neutral region ids to the id each one stands for. The control plane no
// longer accepts them, but state written while it did can still hold one.
var retiredRegionNames = map[string]string{
	"hel1": "eu-north-1",
}

// currentRegionID returns the region id a value held in configuration or
// state stands for: a retired name maps to its id, anything else is itself.
func currentRegionID(region string) string {
	if id, retired := retiredRegionNames[strings.ToLower(region)]; retired {
		return id
	}
	return region
}

// regionChangeRequiresReplace replaces the database only when the planned
// region is a different region, not when state still holds the retired name
// of the planned region (state from before the rename, planned without a
// refresh). An unknown plan (region omitted from the config while another
// attribute changes) is not a move: UseStateForUnknown keeps the state value.
func regionChangeRequiresReplace(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.PlanValue.IsUnknown() {
		return
	}
	resp.RequiresReplace = currentRegionID(req.StateValue.ValueString()) != currentRegionID(req.PlanValue.ValueString())
}

// retiredRegionName refuses a retired region name in configuration at plan
// time, naming the id to write, instead of letting create fail at the API.
type retiredRegionName struct{}

func (retiredRegionName) Description(context.Context) string {
	return "Refuses retired region names such as hel1."
}

func (v retiredRegionName) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (retiredRegionName) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	name := req.ConfigValue.ValueString()
	if id, retired := retiredRegionNames[strings.ToLower(name)]; retired {
		resp.Diagnostics.AddAttributeError(req.Path, "Retired region name",
			fmt.Sprintf("Region %q is no longer accepted; write region = %q, the id of the same region. "+
				"Existing projects already run there, so the change does not replace the database.", name, id))
	}
}

// postgresVersionUnchanged refuses to plan a different Postgres major for an
// existing project. Replacing the project would destroy the database (a
// non_production project has no delete approval to stop it), and a major
// upgrade is a separate, self-serve operation (`capydb upgrade major`) whose
// result refresh writes back into state. A config ahead of the database asks
// for that upgrade; a config behind it (the database was upgraded outside
// Terraform) asks to align the config. A project that is being replaced
// anyway - its name changed - may take any major.
type postgresVersionUnchanged struct{}

func (postgresVersionUnchanged) Description(context.Context) string {
	return "A different Postgres major on an existing project is a plan error, not a replacement."
}

func (m postgresVersionUnchanged) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (postgresVersionUnchanged) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() ||
		req.StateValue.IsNull() || req.StateValue.IsUnknown() ||
		req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	current, wanted := req.StateValue.ValueString(), req.ConfigValue.ValueString()
	if current == wanted {
		return
	}
	var stateName, planName types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("name"), &stateName)...)
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("name"), &planName)...)
	if resp.Diagnostics.HasError() || !planName.Equal(stateName) {
		return
	}

	var projectID types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &projectID)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if majorNumber(wanted) > majorNumber(current) {
		resp.Diagnostics.AddAttributeError(req.Path, "Postgres major upgrades do not run through Terraform",
			fmt.Sprintf("postgres_version is %q in the configuration, but project %s runs Postgres %s. Terraform "+
				"does not replace the database to change its major. Run `capydb upgrade major --project %s "+
				"--target-major %s` (or upgrade from the dashboard), then run terraform plan again.",
				wanted, projectID.ValueString(), current, projectID.ValueString(), wanted))
		return
	}
	resp.Diagnostics.AddAttributeError(req.Path, "postgres_version is behind the database",
		fmt.Sprintf("postgres_version is %q in the configuration, but project %s already runs Postgres %s "+
			"(it was upgraded outside Terraform). Postgres majors cannot be downgraded and Terraform does not "+
			"replace the database: align the config by setting postgres_version = %q.",
			wanted, projectID.ValueString(), current, current))
}

// majorNumber parses a Postgres major the schema validator already restricted
// to digits; anything unparsable sorts first.
func majorNumber(version string) int {
	major, err := strconv.Atoi(version)
	if err != nil {
		return 0
	}
	return major
}

// optionalString maps a field the API omits when empty to null rather than "".
func optionalString(value string) types.String {
	if value == "" {
		return types.StringNull()
	}
	return types.StringValue(value)
}
