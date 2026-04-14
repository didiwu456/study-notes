package leopard_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	leopard "github.com/yourorg/leopard-spicedb"
)

// =============================================================================
// Example: Setting up the schema and writing relationships with caveats
// =============================================================================

func Example_writeRelationshipsWithCaveats() {
	ctx := context.Background()

	// These would go through the SpiceDB WriteRelationships API.
	// Shown here as pseudo-code to illustrate the caveat attachment pattern.

	// 1. Organization structure
	writeRel("organization:acme#admin@user:alice")
	writeRel("organization:acme#member@user:alice")
	writeRel("organization:acme#member@user:bob")
	writeRel("organization:acme#member@user:charlie")
	writeRel("organization:acme#security_officer@user:alice")

	// 2. Team with nested groups and exclusions
	writeRel("team:engineering#org@organization:acme")
	writeRel("team:engineering#member@user:bob")
	writeRel("team:engineering#member@user:charlie")

	writeRel("team:platform#org@organization:acme")
	writeRel("team:platform#member@team:engineering#member") // nested!
	writeRel("team:platform#excluded@user:charlie")          // charlie excluded from platform

	// 3. Project with blocked users
	writeRel("project:atlas#org@organization:acme")
	writeRel("project:atlas#owner@user:alice")
	writeRel("project:atlas#contributor@team:engineering#effective_member")
	writeRel("project:atlas#blocked@user:charlie") // charlie blocked at project level

	// 4. Folder with IP-gated write access
	writeRel("folder:designs#project@project:atlas")
	writeRelWithCaveat(
		"folder:designs#writer@user:bob",
		"ip_allowlist",
		map[string]any{
			"allowed_cidrs": []string{"10.0.0.0/8", "172.16.0.0/12"},
		},
	)
	writeRel("folder:designs#reader@team:engineering#effective_member")

	// 5. Document with multiple caveats demonstrating intersection & exclusion
	writeRelWithCaveat(
		"document:arch-rfc#editor@user:bob",
		"ip_allowlist",
		map[string]any{
			"allowed_cidrs": []string{"10.0.0.0/8"},
		},
	)
	writeRelWithCaveat(
		"document:arch-rfc#commenter@team:engineering#effective_member",
		"time_window",
		map[string]any{
			"start_hour": 9,
			"end_hour":   18,
			"timezone":   "America/New_York",
		},
	)
	writeRelWithCaveat(
		"document:arch-rfc#viewer@user:bob",
		"classification_clearance",
		map[string]any{
			"required_clearance": 3,
		},
	)
	writeRelWithCaveat(
		"document:arch-rfc#reviewer@user:alice",
		"mfa_verified",
		map[string]any{
			"max_age_seconds": 3600,
		},
	)
	writeRel("document:arch-rfc#embargoed_from@user:charlie") // ITAR exclusion
	writeRelWithCaveat(
		"document:arch-rfc#export_viewer@user:bob",
		"geo_fence",
		map[string]any{
			"allowed_countries": []string{"US", "CA", "GB"},
		},
	)
	writeRel("document:arch-rfc#folder@folder:designs")
	writeRel("document:arch-rfc#owner@user:alice")

	_ = ctx
}

// =============================================================================
// Example: Checking permissions with runtime caveat context
// =============================================================================

func Example_checkPermissions() {
	ctx := context.Background()

	svc, _ := leopard.NewLeopardService(leopard.LeopardConfig{
		SpiceDBEndpoint: "localhost:50051",
		GroupTypes:       []string{"team", "organization"},
		PermDefs:         buildPermissionDefs(),
	})
	svc.Bootstrap(ctx, leopard.LeopardConfig{GroupTypes: []string{"team", "organization"}})

	// -----------------------------------------------------------------
	// Check 1: Can Bob EDIT the document?
	// Requires: editor relation + folder write + ip_allowlist caveat
	// This exercises INTERSECTION (editor & folder->write) and CAVEAT
	// -----------------------------------------------------------------
	result, _ := svc.CheckPermission(
		ctx,
		leopard.ObjectRef{Type: "document", ID: "arch-rfc"},
		"edit",
		leopard.SubjectRef{Type: "user", ID: "bob"},
		map[string]any{
			"user_ip": "10.1.2.3", // passes ip_allowlist
		},
	)
	fmt.Printf("Bob edit (from corporate): %v\n", result) // Allowed

	// -----------------------------------------------------------------
	// Check 2: Can Bob EDIT from an external IP?
	// Same check, but caveat will fail
	// -----------------------------------------------------------------
	result, _ = svc.CheckPermission(
		ctx,
		leopard.ObjectRef{Type: "document", ID: "arch-rfc"},
		"edit",
		leopard.SubjectRef{Type: "user", ID: "bob"},
		map[string]any{
			"user_ip": "203.0.113.5", // fails ip_allowlist
		},
	)
	fmt.Printf("Bob edit (from external):  %v\n", result) // Denied

	// -----------------------------------------------------------------
	// Check 3: Can Charlie VIEW the document?
	// Charlie is embargoed_from → EXCLUSION removes him from view
	// Even though he's in team:engineering
	// -----------------------------------------------------------------
	result, _ = svc.CheckPermission(
		ctx,
		leopard.ObjectRef{Type: "document", ID: "arch-rfc"},
		"view",
		leopard.SubjectRef{Type: "user", ID: "charlie"},
		map[string]any{
			"user_clearance": 5,
		},
	)
	fmt.Printf("Charlie view (embargoed): %v\n", result) // Denied

	// -----------------------------------------------------------------
	// Check 4: Can Alice REVIEW?
	// Requires: reviewer & view & mfa_verified caveat
	// This is a TRIPLE INTERSECTION
	// -----------------------------------------------------------------
	result, _ = svc.CheckPermission(
		ctx,
		leopard.ObjectRef{Type: "document", ID: "arch-rfc"},
		"review",
		leopard.SubjectRef{Type: "user", ID: "alice"},
		map[string]any{
			"mfa_completed":  true,
			"mfa_timestamp":  time.Now().Add(-10 * time.Minute),
		},
	)
	fmt.Printf("Alice review (MFA fresh): %v\n", result) // Allowed

	// -----------------------------------------------------------------
	// Check 5: Can Bob EXPORT the document?
	// Requires: export_viewer & view & geo_fence caveat
	// -----------------------------------------------------------------
	result, _ = svc.CheckPermission(
		ctx,
		leopard.ObjectRef{Type: "document", ID: "arch-rfc"},
		"export",
		leopard.SubjectRef{Type: "user", ID: "bob"},
		map[string]any{
			"user_country":   "US",
			"user_clearance": 3,
		},
	)
	fmt.Printf("Bob export (from US):     %v\n", result) // Allowed

	result, _ = svc.CheckPermission(
		ctx,
		leopard.ObjectRef{Type: "document", ID: "arch-rfc"},
		"export",
		leopard.SubjectRef{Type: "user", ID: "bob"},
		map[string]any{
			"user_country":   "CN",
			"user_clearance": 3,
		},
	)
	fmt.Printf("Bob export (from CN):     %v\n", result) // Denied (geo_fence)

	// -----------------------------------------------------------------
	// LookupSubjects: who can view this document right now?
	// -----------------------------------------------------------------
	subjects, _ := svc.LookupSubjects(
		ctx,
		leopard.ObjectRef{Type: "document", ID: "arch-rfc"},
		"view",
		map[string]any{
			"user_clearance": 3,
		},
	)
	fmt.Printf("Viewers: %v\n", subjects) // [alice, bob] (not charlie — embargoed)
}

// =============================================================================
// Permission definition builder — mirrors the schema.zed definitions
// =============================================================================

func buildPermissionDefs() map[string][]leopard.PermissionDef {
	return map[string][]leopard.PermissionDef{
		"document": {
			{
				Name: "view",
				Operands: []leopard.PermissionOperand{
					{Source: "viewer", Op: leopard.SetUnion, Caveats: []string{"classification_clearance"}},
					{Source: "folder->read", Op: leopard.SetUnion},
					{Source: "owner", Op: leopard.SetUnion},
					{Source: "commenter", Op: leopard.SetUnion},
					{Source: "editor", Op: leopard.SetUnion},
					{Source: "reviewer", Op: leopard.SetUnion},
					{Source: "embargoed_from", Op: leopard.SetExclusion}, // EXCLUSION
				},
			},
			{
				Name: "edit",
				Operands: []leopard.PermissionOperand{
					{Source: "editor", Op: leopard.SetUnion, Caveats: []string{"ip_allowlist"}},
					{Source: "owner", Op: leopard.SetUnion},
					{Source: "folder->write", Op: leopard.SetIntersection}, // INTERSECTION
					{Source: "embargoed_from", Op: leopard.SetExclusion},   // EXCLUSION
				},
			},
			{
				Name: "comment",
				Operands: []leopard.PermissionOperand{
					{Source: "commenter", Op: leopard.SetUnion, Caveats: []string{"time_window"}},
					{Source: "view", Op: leopard.SetIntersection}, // must also have view
					{Source: "embargoed_from", Op: leopard.SetExclusion},
				},
			},
			{
				Name: "review",
				Operands: []leopard.PermissionOperand{
					{Source: "reviewer", Op: leopard.SetUnion, Caveats: []string{"mfa_verified"}},
					{Source: "view", Op: leopard.SetIntersection}, // INTERSECTION with view
				},
			},
			{
				Name: "export",
				Operands: []leopard.PermissionOperand{
					{Source: "export_viewer", Op: leopard.SetUnion, Caveats: []string{"geo_fence"}},
					{Source: "view", Op: leopard.SetIntersection}, // INTERSECTION with view
				},
			},
			{
				Name: "delete",
				Operands: []leopard.PermissionOperand{
					{Source: "owner", Op: leopard.SetUnion},
					{Source: "folder->manage", Op: leopard.SetIntersection}, // owner AND folder admin
				},
			},
		},
		"folder": {
			{
				Name: "read",
				Operands: []leopard.PermissionOperand{
					{Source: "reader", Op: leopard.SetUnion},
					{Source: "parent->read", Op: leopard.SetUnion},
					{Source: "project->view", Op: leopard.SetUnion},
					{Source: "denied", Op: leopard.SetExclusion},
				},
			},
			{
				Name: "write",
				Operands: []leopard.PermissionOperand{
					{Source: "writer", Op: leopard.SetUnion, Caveats: []string{"ip_allowlist"}},
					{Source: "parent->write", Op: leopard.SetUnion},
					{Source: "denied", Op: leopard.SetExclusion},
				},
			},
		},
		"team": {
			{
				Name: "effective_member",
				Operands: []leopard.PermissionOperand{
					{Source: "member", Op: leopard.SetUnion},
					{Source: "excluded", Op: leopard.SetExclusion},     // EXCLUSION
					{Source: "org->is_member", Op: leopard.SetIntersection}, // INTERSECTION
				},
			},
		},
	}
}

// Placeholder helpers for the example
func writeRel(rel string)                                            {}
func writeRelWithCaveat(rel, caveat string, ctx map[string]any)      {}
