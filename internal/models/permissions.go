package models

import (
	"fmt"
	"strings"
)

// PermissionDescriptor is posted to iag-authentication at startup.
type PermissionDescriptor struct {
	Name        string
	Description string
}

// crudEntities drive the generic view/add/change/delete permission set. Every
// entity registered as a CRUD Resource (handlers.Resource.Entity) MUST appear
// here, otherwise its routes enforce a permission that is never seeded and the
// routes 403 permanently. handlers.Resource.Register fail-fasts on a mismatch,
// and TestCRUDEntitiesYieldFullVerbSet guards the catalogue side.
var crudEntities = []string{
	"vehicle", "driver", "jmp", "cargo", "cargo_doc",
	"maintenance_item", "part", "tyre", "trip",
	"safety_event", "compliance_item", "service_request",
	"task_item", "deployment_day", "fuel_record", "fuel_request",
	"inspection_template", "vehicle_inspection", "pm_schedule",
	// The driver–vehicle authorisation matrix (FR-DRV-04).
	"vehicle_category", "permit_class", "permit_authorisation",
	// Operations records (0057) and the carrier master.
	"weighbridge_ticket", "vehicle_diagnostic", "driver_hos_log",
	"driver_safety_score", "fuel_card_reconciliation", "service_reminder",
	"emissions_entry", "route_eta", "trip_pod",
	"fuel_card", "fuel_card_transaction",
	// The Logistics desk's records (0069) and the carrier master (0057) moved
	// to iag-logistics-service, which checks logistics.* codenames.
	// Vehicle pools (0073): which team may use which vehicle, when.
	"vehicle_pool", "vehicle_pool_member", "vehicle_cost_rate",
	// The issues register (0083).
	"fleet_issue",
	// The Fleet desk's own lists (0084): budgets, purchase orders, counts…
	"desk_record",
}

var workflowPermissions = []PermissionDescriptor{
	// Vehicle availability (0073): every app's vehicle picker reads it; only
	// Fleet planners may book a vehicle that is not free, with a note.
	{Name: "fleet.view_vehicle_availability", Description: "See which vehicles are free, and why not"},
	{Name: "fleet.override_vehicle_availability", Description: "Book a vehicle that is not free (in the workshop or in another team's pool), with a note"},
	{Name: "fleet.withdraw_logistics_requests", Description: "Withdraw any vehicle request Logistics sent Fleet, not only your own"},
	{Name: "fleet.withdraw_distribution_requests", Description: "Withdraw any vehicle request Distribution sent Fleet, not only your own"},
	{Name: "fleet.approve_mileage_jmp", Description: "Approve JMP mileage claims"},
	{Name: "fleet.manage_approval_chains", Description: "Change who approves fleet requests, journeys and fuel, and in what order"},
	{Name: "fleet.override_budget", Description: "Approve spending over a department's budget: fuel requests that go over it, and decisions on budget requests"},
	{Name: "fleet.approve_purchase_order", Description: "Approve a Fleet purchase order for the department, before it goes to Procurement"},
	{Name: "fleet.approve_fuel_request", Description: "Approve or reject fuel requests"},
	{Name: "fleet.approve_service_request", Description: "Approve or reject service requests"},
	{Name: "fleet.approve_assignment", Description: "Approve the vehicle/driver assignment"},
	{Name: "fleet.approve_jmp", Description: "Approve a journey plan for dispatch"},
	{Name: "fleet.approve_deployment", Description: "Approve deployment / release of a vehicle"},
	{Name: "fleet.change_vehicle_lifecycle", Description: "Move a vehicle through its asset lifecycle (ground, hold for disposal, dispose)"},
	{Name: "fleet.override_gate_order", Description: "Bypass status-ordering gates (out-of-order dispatch/JMP transitions; audit-logged)"},
	{Name: "fleet.complete_toolbox_jmp", Description: "Complete toolbox talk on JMP"},
	{Name: "fleet.complete_jmp", Description: "Mark an active JMP as completed"},
	{Name: "fleet.cancel_jmp", Description: "Cancel a JMP"},
	{Name: "fleet.advance_stage_cargo", Description: "Advance cargo workflow stage"},
	{Name: "fleet.offload_cargo", Description: "Offload cargo"},
	{Name: "fleet.demobilise_cargo", Description: "Demobilise cargo"},
	{Name: "fleet.assign_request", Description: "Assign service requests"},
	{Name: "fleet.complete_task", Description: "Complete fleet task items"},
	{Name: "fleet.seed_deployment", Description: "Seed deployment day data"},
	{Name: "fleet.add_deployment_entry", Description: "Add deployment entries"},
	{Name: "fleet.simulate_vehicles", Description: "Run vehicle simulation tick"},
	{Name: "fleet.view_telemetry", Description: "View vehicle telemetry"},
	{Name: "fleet.manage_iot_device", Description: "Manage IoT devices"},
	{Name: "fleet.view_notification", Description: "View in-app notifications"},
	{Name: "fleet.change_notification", Description: "Update notification state"},
	// pm_schedule view/add/change/delete come from the generic crudEntities set.
	{Name: "fleet.view_operator_ticker", Description: "View operator ticker"},
	{Name: "fleet.change_operator_ticker", Description: "Update operator ticker"},
	{Name: "fleet.view_audit_entry", Description: "View fleet audit log"},
	{Name: "fleet.export_data", Description: "Export fleet data"},
	{Name: "fleet.import_data", Description: "Import fleet data"},
	{Name: "fleet.reset_data", Description: "Reset fleet demo data"},
}

// PermissionDescriptors returns fleet.* codenames for central auth registration.
// API handlers accept unprefixed legacy aliases (view_vehicle ↔ fleet.view_vehicle).
func PermissionDescriptors() []PermissionDescriptor {
	out := make([]PermissionDescriptor, 0, len(crudEntities)*4+len(workflowPermissions))
	for _, entity := range crudEntities {
		label := strings.ReplaceAll(entity, "_", " ")
		for _, pair := range []struct{ act, verb string }{
			{"view", "View"},
			{"add", "Add"},
			{"change", "Change"},
			{"delete", "Delete"},
		} {
			out = append(out, PermissionDescriptor{
				Name:        fmt.Sprintf("fleet.%s_%s", pair.act, entity),
				Description: fmt.Sprintf("%s %s", pair.verb, label),
			})
		}
	}
	out = append(out, workflowPermissions...)
	return out
}

// CRUDEntities returns the entities that get a generic view/add/change/delete
// permission set. Kept as the single source of truth for CRUD route entities.
func CRUDEntities() []string {
	return append([]string(nil), crudEntities...)
}

// IsCatalogued reports whether a permission codename is in the registered
// catalogue, accepting either the prefixed form ("fleet.view_vehicle") or the
// legacy unprefixed alias ("view_vehicle") that API handlers enforce.
func IsCatalogued(codename string) bool {
	name := codename
	if !strings.HasPrefix(name, "fleet.") {
		name = "fleet." + name
	}
	for _, d := range PermissionDescriptors() {
		if d.Name == name {
			return true
		}
	}
	return false
}
