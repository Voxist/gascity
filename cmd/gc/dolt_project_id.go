package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	gcapi "github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/beads/proxyendpoint"
	"github.com/gastownhall/gascity/internal/doltpool"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/spf13/cobra"
	beadslib "github.com/steveyegge/beads"
)

type managedDoltProjectIDReport struct {
	ProjectID           string
	MetadataUpdated     bool
	DatabaseUpdated     bool
	IdentityFileUpdated bool
	Source              string
	Layer               string
}

var (
	projectIdentityDisplayPath  = filepath.ToSlash(contract.ProjectIdentityPath(""))
	projectIdentityProjectIDRef = projectIdentityDisplayPath + "#project.id"
)

type reconcileAction int

const (
	actionNoOp reconcileAction = iota
	actionRefuseL1L3Mismatch
	actionRepairL2
	actionSeedL3
	actionRepairL2SeedL3
	actionSeedL2
	actionSeedL2L3
	actionMigrateFromL2
	actionRefuseLegacyMismatch
	actionMigrateL1SeedL3
	actionAdoptFromL3SeedL2
	actionGenerate
)

// writesIdentity reports whether acting on this decision would WRITE an
// identity somewhere (repair, seed, migrate, adopt or mint). It gates the
// UNREADABLE-city.toml guard only: a torn read (city-config-reload pulls
// city.toml every 120s) must not fail a scope whose own layers already agree,
// or one transient parse error takes every managed store down at once —
// including scopes the map never mentioned. That condition clears itself on
// the next read, and once the file parses again the canonical guards apply
// normally. A canonical mismatch we CAN read is a different matter and
// refuses unconditionally; see the L0 pre-heal.
func (d reconcileDecision) writesIdentity() bool {
	switch d.Action {
	case actionNoOp, actionRefuseL1L3Mismatch, actionRefuseLegacyMismatch:
		return false
	default:
		return true
	}
}

type reconcileDecision struct {
	Action     reconcileAction
	ResolvedID string
	L1ID       string
	L2ID       string
	L3ID       string
	Source     string
	Layer      string
	WriteL1    bool
	WriteL2    bool
	WriteL3    bool
}

func newEnsureProjectIDCmd(stdout, stderr io.Writer) *cobra.Command {
	var (
		metadataPath string
		host         string
		port         string
		user         string
		database     string
		cityPath     string
	)
	cmd := &cobra.Command{
		Use:    "ensure-project-id",
		Short:  "Ensure local metadata and the Dolt metadata table share a project identity",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rec, closeRecorder := openProjectIdentityEventRecorder(cityPath, stderr)
			defer closeRecorder()
			target := contract.DoltConnectionTarget{
				Host: host, Port: port, User: user, Database: database,
			}
			// An omitted --port means "resolve from the binding bd persisted";
			// an explicitly empty --port still fails loudly as a missing port.
			if !cmd.Flags().Changed("port") {
				var err error
				target, err = resolveProviderOwnedProjectIdentityTarget(metadataPath, cityPath, database, user)
				if err != nil {
					fmt.Fprintf(stderr, "gc dolt-state ensure-project-id: %v\n", err) //nolint:errcheck
					return errExit
				}
			}
			report, err := ensureManagedDoltProjectIDAtTarget(metadataPath, target, cityPath, rec)
			if err != nil {
				fmt.Fprintf(stderr, "gc dolt-state ensure-project-id: %v\n", err) //nolint:errcheck
				return errExit
			}
			for _, line := range managedDoltProjectIDFields(report) {
				if _, writeErr := fmt.Fprintln(stdout, line); writeErr != nil {
					fmt.Fprintf(stderr, "gc dolt-state ensure-project-id: %v\n", writeErr) //nolint:errcheck
					return errExit
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&metadataPath, "metadata", "", "path to .beads/metadata.json")
	cmd.Flags().StringVar(&host, "host", "", "Dolt host")
	cmd.Flags().StringVar(&port, "port", "", "Dolt port")
	cmd.Flags().StringVar(&user, "user", "", "Dolt user")
	cmd.Flags().StringVar(&database, "database", "", "Dolt database")
	cmd.Flags().StringVar(&cityPath, "city", "", "city root (required for event emission)")
	_ = cmd.MarkFlagRequired("city")
	_ = cmd.MarkFlagRequired("metadata")
	_ = cmd.MarkFlagRequired("database")
	return cmd
}

func openProjectIdentityEventRecorder(cityPath string, stderr io.Writer) (events.Recorder, func()) {
	rec, err := openCityEventsLog(cityPath, io.Discard)
	if err != nil {
		fmt.Fprintf(stderr, "gc dolt-state ensure-project-id: events recorder unavailable: %v\n", err) //nolint:errcheck
		return events.Discard, func() {}
	}
	return rec, func() {
		_ = rec.Close()
	}
}

func ensureManagedDoltProjectIDWithRecorder(metadataPath, host, port, user, database string, cityPath string, rec events.Recorder) (managedDoltProjectIDReport, error) { //nolint:unparam // host is part of the connection target it forwards; this fork's callers all dial loopback, upstream's keep the same signature
	return ensureManagedDoltProjectIDAtTarget(metadataPath, contract.DoltConnectionTarget{
		Host: host, Port: port, User: user, Database: database,
	}, cityPath, rec)
}

func ensureManagedDoltProjectIDAtTarget(metadataPath string, target contract.DoltConnectionTarget, cityPath string, rec events.Recorder) (managedDoltProjectIDReport, error) {
	metadataPath = strings.TrimSpace(metadataPath)
	if metadataPath == "" {
		return managedDoltProjectIDReport{}, fmt.Errorf("missing metadata path")
	}
	scopeRoot, err := scopeRootFromMetadataPath(metadataPath)
	if err != nil {
		return managedDoltProjectIDReport{}, err
	}
	target.Database = strings.TrimSpace(target.Database)
	target.Socket = strings.TrimSpace(target.Socket)
	target.Host = strings.TrimSpace(target.Host)
	target.Port = strings.TrimSpace(target.Port)
	target.User = strings.TrimSpace(target.User)
	database := target.Database
	if database == "" {
		return managedDoltProjectIDReport{}, fmt.Errorf("missing database")
	}

	fs := fsys.OSFS{}
	identityProjectID, identityOK, err := contract.ReadProjectIdentity(fs, scopeRoot)
	if err != nil {
		return managedDoltProjectIDReport{}, err
	}

	metadataProjectID, err := readManagedMetadataProjectID(metadataPath)
	if err != nil {
		return managedDoltProjectIDReport{}, err
	}
	metadataOK := metadataProjectID != ""

	// TCP and socket handles are pooled by internal/doltpool and never
	// closed here. A local proxied-server scope's TCP endpoint is its bd
	// proxy's data port, which serves only a BDPROXY1-authenticated
	// connection, so it gets a private handle that dials through the proxy
	// root and is closed before return (identitySessionDialsThroughProxy).
	var db *sql.DB
	switch {
	case target.Socket != "":
		db, err = managedDoltOpenDatabaseSocket(target.Socket, target.User, database)
	case identitySessionDialsThroughProxy(target):
		db, err = providerOwnedProxyOpenDatabase(scopeRoot, target.Host, target.Port, target.User, database)
		if err == nil {
			defer db.Close() //nolint:errcheck // private handle; nothing to report after the identity work
		}
	default:
		db, err = managedDoltOpenDatabase(target.Host, target.Port, target.User, database)
	}
	if err != nil {
		return managedDoltProjectIDReport{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return managedDoltProjectIDReport{}, err
	}

	databaseProjectID, ok, err := readDatabaseProjectID(ctx, db)
	if err != nil {
		return managedDoltProjectIDReport{}, err
	}

	// L0 pre-heal: city.toml [identity_map] is the canonical source for a
	// rig's identity. When L1 is absent or was regenerated to the wrong value,
	// repair L1+L2 from L0 before reconcile runs, provided L3 either confirms
	// L0 or is empty (re-initialized database). When L3 or L2 contradicts L0
	// there is no safe repair, so refuse rather than let reconcile adopt or
	// mint an identity. This closes the recovery gap from the 2026-06-20
	// incident (vp-cz7o.21).
	var preHeal l0PreHealResult
	if cityPath != "" {
		l0, l0ok, l0err := readCityIdentityMapEntry(cityPath, scopeRoot)
		switch {
		case l0err != nil:
			// Fail closed ONLY if a write is pending: an unreadable city.toml
			// must never let reconcile mint or adopt an identity the canonical
			// map may already name, but it must not fail a scope whose layers
			// already agree (nothing to get wrong) — including scopes the map
			// never mentioned. The payload has no reason field, so the read
			// error travels in new_id; the l0_read_error source tells consumers
			// it is not an id.
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "l0_read_error", "L0", "", l0err.Error())
			if pending := decideReconcile(identityProjectID, identityOK, metadataProjectID, metadataOK, databaseProjectID, ok); pending.writesIdentity() {
				return managedDoltProjectIDReport{}, fmt.Errorf("reading city identity map for %s: %w", scopeRoot, l0err)
			}
		case l0ok && ok && databaseProjectID != l0:
			// The map disagrees with the database: refuse, whether or not a
			// write is pending. A fully propagated disagreement (L1==L2==L3,
			// all differing from the map) is indistinguishable from a stale
			// map entry, and the two failures are not symmetric — opening on a
			// non-canonical id keys this rig's beads to an identity its
			// refs/dolt/data backups do not carry (the vp-cz7o.21 recovery
			// path), silently and durably, while refusing is loud, immediate,
			// and cleared by a one-line city.toml edit that the message names.
			// Loud and fixable beats silent and durable.
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "canonical_l3_mismatch", "L0", l0, databaseProjectID)
			return managedDoltProjectIDReport{}, formatCanonicalMismatchError(scopeRoot, l0, "database", databaseProjectID)
		case l0ok && ok && (!identityOK || identityProjectID != l0):
			// DB confirms the canonical ID; L1 is absent or stale. Auto-repair.
			preHeal, err = restoreIdentityFromCanonical(fs, scopeRoot, metadataPath, l0)
			if err != nil {
				return managedDoltProjectIDReport{}, err
			}
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "restored_from_canonical", "L0", identityProjectID, l0)
			identityProjectID, identityOK = l0, true
			metadataProjectID, metadataOK = l0, true
		case l0ok && !ok && identityOK && identityProjectID != l0:
			// L1 disagrees with L0 and there is no L3 to break the tie: refuse
			// rather than let reconcile seed L3 from the wrong L1.
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "canonical_l1_mismatch", "L0", l0, identityProjectID)
			return managedDoltProjectIDReport{}, formatCanonicalMismatchError(scopeRoot, l0, "identity file", identityProjectID)
		case l0ok && !ok && !identityOK:
			// Re-initialized (empty) database and no L1: restore L1+L2 from L0
			// and let reconcile seed L3 from L1. An L2 that disagrees with L0
			// has no L3 to break the tie, so it is refused rather than guessed.
			if metadataOK && metadataProjectID != l0 {
				emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "canonical_l2_mismatch", "L0", l0, metadataProjectID)
				return managedDoltProjectIDReport{}, formatCanonicalMismatchError(scopeRoot, l0, "metadata.json", metadataProjectID)
			}
			preHeal, err = restoreIdentityFromCanonical(fs, scopeRoot, metadataPath, l0)
			if err != nil {
				return managedDoltProjectIDReport{}, err
			}
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "restored_from_canonical", "L0", "", l0)
			identityProjectID, identityOK = l0, true
			metadataProjectID, metadataOK = l0, true
		}
	}

	decision := decideReconcile(identityProjectID, identityOK, metadataProjectID, metadataOK, databaseProjectID, ok)
	seedL3 := func(ctx context.Context, projectID string) (bool, error) {
		return seedDatabaseProjectID(ctx, db, projectID)
	}
	report, err := applyReconcileDecision(ctx, fs, scopeRoot, metadataPath, decision, cityPath, rec, seedL3)
	if err != nil {
		return managedDoltProjectIDReport{}, err
	}
	return preHeal.overlay(report), nil
}

// l0PreHealResult records which layers the L0 pre-heal rewrote so the final
// report reflects them; after the pre-heal, reconcile sees the layers in
// agreement and would otherwise report a plain match.
type l0PreHealResult struct {
	applied         bool
	identityUpdated bool
	metadataUpdated bool
}

func (p l0PreHealResult) overlay(report managedDoltProjectIDReport) managedDoltProjectIDReport {
	if !p.applied {
		return report
	}
	report.IdentityFileUpdated = report.IdentityFileUpdated || p.identityUpdated
	report.MetadataUpdated = report.MetadataUpdated || p.metadataUpdated
	report.Source = "restored_from_canonical"
	report.Layer = "l0"
	return report
}

// restoreIdentityFromCanonical writes the canonical L0 id into L1 and L2.
// Callers only invoke it when L1 is absent or holds a different id, so the
// identity file always counts as updated; L2 may already match.
func restoreIdentityFromCanonical(fs fsys.FS, scopeRoot, metadataPath, canonical string) (l0PreHealResult, error) {
	if err := contract.WriteProjectIdentity(fs, scopeRoot, canonical); err != nil {
		return l0PreHealResult{}, fmt.Errorf("L0 pre-heal write identity: %w", err)
	}
	metadataUpdated, err := writeManagedMetadataProjectID(metadataPath, canonical)
	if err != nil {
		return l0PreHealResult{}, fmt.Errorf("L0 pre-heal write metadata: %w", err)
	}
	return l0PreHealResult{
		applied:         true,
		identityUpdated: true,
		metadataUpdated: metadataUpdated,
	}, nil
}

func resolveProviderOwnedProjectIdentityTarget(metadataPath, cityPath, database, user string) (contract.DoltConnectionTarget, error) {
	return resolveProviderOwnedProjectIdentityTargetWithProcessTable(metadataPath, cityPath, database, user, proxyendpoint.DefaultProcessTable())
}

func resolveProviderOwnedProjectIdentityTargetWithProcessTable(metadataPath, cityPath, database, user string, processTable proxyendpoint.ProcessTable) (contract.DoltConnectionTarget, error) {
	scopeRoot, err := scopeRootFromMetadataPath(metadataPath)
	if err != nil {
		return contract.DoltConnectionTarget{}, err
	}
	target, err := contract.ResolveDoltConnectionTarget(fsys.OSFS{}, cityPath, scopeRoot)
	if err != nil {
		return contract.DoltConnectionTarget{}, fmt.Errorf("resolve provider-owned Dolt binding: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(target.DoltMode), "proxied-server") && target.Socket == "" && target.Port == "" {
		target, err = resolveLocalProxiedProjectIdentityTarget(scopeRoot, target, processTable)
		if err != nil {
			return contract.DoltConnectionTarget{}, err
		}
	}
	if target.Socket == "" && target.Port == "" {
		return contract.DoltConnectionTarget{}, fmt.Errorf("provider-owned Dolt binding for %s has no SQL endpoint", scopeRoot)
	}
	target.Database = strings.TrimSpace(database)
	if strings.TrimSpace(user) != "" {
		target.User = strings.TrimSpace(user)
	}
	return target, nil
}

func resolveLocalProxiedProjectIdentityTarget(scopeRoot string, target contract.DoltConnectionTarget, processTable proxyendpoint.ProcessTable) (contract.DoltConnectionTarget, error) {
	root, err := proxyendpoint.ProviderRoot(scopeRoot)
	if err != nil {
		return contract.DoltConnectionTarget{}, fmt.Errorf("resolve provider-owned proxy root for %s: %w", scopeRoot, err)
	}
	endpoint := proxyendpoint.Inspect(root, processTable)
	if !endpoint.Verdict.Live() {
		if endpoint.Err == nil {
			return contract.DoltConnectionTarget{}, fmt.Errorf("provider-owned proxy endpoint %s is not live (%s)", root, endpoint.Verdict)
		}
		return contract.DoltConnectionTarget{}, fmt.Errorf("provider-owned proxy endpoint %s is not live (%s): %w", root, endpoint.Verdict, endpoint.Err)
	}
	target.Host = proxyendpoint.Host
	target.Port = strconv.Itoa(endpoint.Record.Port)
	target.Socket = ""
	target.External = false
	return target, nil
}

func managedDoltProjectIDFields(report managedDoltProjectIDReport) []string {
	return []string{
		"project_id\t" + report.ProjectID,
		"metadata_updated\t" + strconv.FormatBool(report.MetadataUpdated),
		"database_updated\t" + strconv.FormatBool(report.DatabaseUpdated),
		"source\t" + report.Source,
		"identity_file_updated\t" + strconv.FormatBool(report.IdentityFileUpdated),
		"layer\t" + report.Layer,
	}
}

func scopeRootFromMetadataPath(metadataPath string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(metadataPath))
	if filepath.Base(cleaned) != "metadata.json" || filepath.Base(filepath.Dir(cleaned)) != ".beads" {
		return "", fmt.Errorf("metadata path %q is not <scope>/.beads/metadata.json", metadataPath)
	}
	return filepath.Dir(filepath.Dir(cleaned)), nil
}

func decideReconcile(l1 string, l1ok bool, l2 string, l2ok bool, l3 string, l3ok bool) reconcileDecision {
	if l1ok {
		switch {
		case l2ok && l3ok:
			switch {
			case l1 == l2 && l2 == l3:
				return reconcileDecision{Action: actionNoOp, ResolvedID: l1, Source: "match", Layer: "l1"}
			case l1 == l2 && l1 != l3:
				return reconcileDecision{Action: actionRefuseL1L3Mismatch, L1ID: l1, L2ID: l2, L3ID: l3}
			case l1 != l2 && l1 == l3:
				return reconcileDecision{Action: actionRepairL2, ResolvedID: l1, L1ID: l1, L2ID: l2, L3ID: l3, Source: "l2-repair", Layer: "l1", WriteL2: true}
			default:
				return reconcileDecision{Action: actionRefuseL1L3Mismatch, L1ID: l1, L2ID: l2, L3ID: l3}
			}
		case l2ok && !l3ok:
			if l1 == l2 {
				return reconcileDecision{Action: actionSeedL3, ResolvedID: l1, L1ID: l1, L2ID: l2, Source: "l3-seed", Layer: "l1", WriteL3: true}
			}
			return reconcileDecision{Action: actionRepairL2SeedL3, ResolvedID: l1, L1ID: l1, L2ID: l2, Source: "l2-repair-l3-seed", Layer: "l1", WriteL2: true, WriteL3: true}
		case !l2ok && l3ok:
			if l1 == l3 {
				return reconcileDecision{Action: actionSeedL2, ResolvedID: l1, L1ID: l1, L3ID: l3, Source: "l2-seed", Layer: "l1", WriteL2: true}
			}
			return reconcileDecision{Action: actionRefuseL1L3Mismatch, L1ID: l1, L3ID: l3}
		default:
			return reconcileDecision{Action: actionSeedL2L3, ResolvedID: l1, L1ID: l1, Source: "l2-l3-seed", Layer: "l1", WriteL2: true, WriteL3: true}
		}
	}

	switch {
	case l2ok && l3ok:
		if l2 == l3 {
			return reconcileDecision{Action: actionMigrateFromL2, ResolvedID: l2, L2ID: l2, L3ID: l3, Source: "l1-migrate-from-l2", Layer: "l2", WriteL1: true}
		}
		return reconcileDecision{Action: actionRefuseLegacyMismatch, L2ID: l2, L3ID: l3}
	case l2ok && !l3ok:
		return reconcileDecision{Action: actionMigrateL1SeedL3, ResolvedID: l2, L2ID: l2, Source: "l1-migrate-l3-seed", Layer: "l2", WriteL1: true, WriteL3: true}
	case !l2ok && l3ok:
		return reconcileDecision{Action: actionAdoptFromL3SeedL2, ResolvedID: l3, L3ID: l3, Source: "l1-adopt-l2-seed", Layer: "l3", WriteL1: true, WriteL2: true}
	default:
		return reconcileDecision{Action: actionGenerate, Source: "generated", Layer: "generated", WriteL1: true, WriteL2: true, WriteL3: true}
	}
}

func applyReconcileDecision(ctx context.Context, fs fsys.FS, scopeRoot string, metadataPath string, decision reconcileDecision, cityPath string, rec events.Recorder, seedL3 func(context.Context, string) (bool, error)) (managedDoltProjectIDReport, error) {
	report := managedDoltProjectIDReport{
		ProjectID: decision.ResolvedID,
		Source:    decision.Source,
		Layer:     decision.Layer,
	}

	switch decision.Action {
	case actionNoOp:
		return report, nil
	case actionRefuseL1L3Mismatch:
		return managedDoltProjectIDReport{}, formatL1L3MismatchError(decision.L1ID, decision.L3ID)
	case actionRefuseLegacyMismatch:
		return managedDoltProjectIDReport{}, formatLegacyL2L3MismatchError(decision.L2ID, decision.L3ID)
	case actionRepairL2:
		updated, err := writeManagedMetadataProjectID(metadataPath, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		report.MetadataUpdated = updated
		if updated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "cache_repair", "L2", decision.L2ID, decision.ResolvedID)
		}
		return report, nil
	case actionSeedL3:
		updated, err := seedL3(ctx, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		report.DatabaseUpdated = updated
		if updated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "cache_repair", "L3", "", decision.ResolvedID)
		}
		return report, nil
	case actionRepairL2SeedL3:
		metaUpdated, err := writeManagedMetadataProjectID(metadataPath, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if metaUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "cache_repair", "L2", decision.L2ID, decision.ResolvedID)
		}
		dbUpdated, err := seedL3(ctx, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if dbUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "cache_repair", "L3", "", decision.ResolvedID)
		}
		report.MetadataUpdated = metaUpdated
		report.DatabaseUpdated = dbUpdated
		return report, nil
	case actionSeedL2:
		updated, err := writeManagedMetadataProjectID(metadataPath, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		report.MetadataUpdated = updated
		if updated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "cache_repair", "L2", "", decision.ResolvedID)
		}
		return report, nil
	case actionSeedL2L3:
		metaUpdated, err := writeManagedMetadataProjectID(metadataPath, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if metaUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "cache_repair", "L2", "", decision.ResolvedID)
		}
		dbUpdated, err := seedL3(ctx, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if dbUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "cache_repair", "L3", "", decision.ResolvedID)
		}
		report.MetadataUpdated = metaUpdated
		report.DatabaseUpdated = dbUpdated
		return report, nil
	case actionMigrateFromL2:
		updated, err := writeProjectIdentityIfNeeded(fs, scopeRoot, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		report.IdentityFileUpdated = updated
		if updated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "migrated_from_metadata", "L1", "", decision.ResolvedID)
		}
		return report, nil
	case actionMigrateL1SeedL3:
		identityUpdated, err := writeProjectIdentityIfNeeded(fs, scopeRoot, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if identityUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "migrated_from_metadata", "L1", "", decision.ResolvedID)
		}
		dbUpdated, err := seedL3(ctx, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if dbUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "migrated_from_metadata", "L3", "", decision.ResolvedID)
		}
		report.IdentityFileUpdated = identityUpdated
		report.DatabaseUpdated = dbUpdated
		return report, nil
	case actionAdoptFromL3SeedL2:
		identityUpdated, err := writeProjectIdentityIfNeeded(fs, scopeRoot, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if identityUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "migrated_from_database", "L1", "", decision.ResolvedID)
		}
		metaUpdated, err := writeManagedMetadataProjectID(metadataPath, decision.ResolvedID)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		if metaUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "migrated_from_database", "L2", "", decision.ResolvedID)
		}
		report.IdentityFileUpdated = identityUpdated
		report.MetadataUpdated = metaUpdated
		return report, nil
	case actionGenerate:
		projectID, err := generateLocalProjectID()
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		identityUpdated, metaUpdated, dbUpdated, err := writeProjectIdentityToAllLayers(ctx, fs, scopeRoot, projectID, seedL3)
		if err != nil {
			return managedDoltProjectIDReport{}, err
		}
		report.ProjectID = projectID
		report.IdentityFileUpdated = identityUpdated
		report.MetadataUpdated = metaUpdated
		report.DatabaseUpdated = dbUpdated
		if identityUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "generated", "L1", "", projectID)
		}
		if metaUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "generated", "L2", "", projectID)
		}
		if dbUpdated {
			emitProjectIdentityStampedEvent(rec, cityPath, scopeRoot, "generated", "L3", "", projectID)
		}
		return report, nil
	default:
		return managedDoltProjectIDReport{}, fmt.Errorf("unknown project identity reconcile action %d", decision.Action)
	}
}

func emitProjectIdentityStampedEvent(rec events.Recorder, cityPath, scopeRoot, source, layer, oldID, newID string) {
	if rec == nil {
		return
	}
	payload := gcapi.ProjectIdentityStampedPayload{
		ScopeRoot: projectIdentityEventScopeRoot(cityPath, scopeRoot),
		Source:    source,
		Layer:     layer,
		OldID:     oldID,
		NewID:     newID,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	rec.Record(events.Event{
		Type:    events.ProjectIdentityStamped,
		Actor:   "gc dolt-state ensure-project-id",
		Subject: payload.ScopeRoot,
		Payload: data,
	})
}

func projectIdentityEventScopeRoot(cityPath, scopeRoot string) string {
	cityPath = strings.TrimSpace(cityPath)
	scopeRoot = strings.TrimSpace(scopeRoot)
	if cityPath == "" || scopeRoot == "" {
		return filepath.ToSlash(filepath.Clean(scopeRoot))
	}
	rel, err := filepath.Rel(filepath.Clean(cityPath), filepath.Clean(scopeRoot))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(filepath.Clean(scopeRoot))
	}
	if rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

func writeProjectIdentityIfNeeded(fs fsys.FS, scopeRoot string, id string) (bool, error) {
	existing, ok, err := contract.ReadProjectIdentity(fs, scopeRoot)
	if err != nil {
		return false, err
	}
	if ok {
		if existing == id {
			return false, nil
		}
		return false, fmt.Errorf("identity %s already has project.id %q, refusing to overwrite with %q", contract.ProjectIdentityPath(scopeRoot), existing, id)
	}
	if err := contract.WriteProjectIdentity(fs, scopeRoot, id); err != nil {
		return false, err
	}
	return true, nil
}

func writeProjectIdentityToAllLayers(ctx context.Context, fs fsys.FS, scopeRoot string, id string, seedL3 func(context.Context, string) (bool, error)) (l1Updated, l2Updated, l3Updated bool, err error) {
	l1Updated, err = writeProjectIdentityIfNeeded(fs, scopeRoot, id)
	if err != nil {
		return false, false, false, err
	}
	metadataPath := filepath.Join(scopeRoot, ".beads", "metadata.json")
	l2Updated, err = writeManagedMetadataProjectID(metadataPath, id)
	if err != nil {
		return l1Updated, false, false, err
	}
	l3Updated, err = seedL3(ctx, id)
	if err != nil {
		return l1Updated, l2Updated, false, err
	}
	return l1Updated, l2Updated, l3Updated, nil
}

func formatL1L3MismatchError(l1, l3 string) error {
	return fmt.Errorf(
		"PROJECT IDENTITY MISMATCH — refusing to connect:\n"+
			"  canonical "+projectIdentityProjectIDRef+" = %q\n"+
			"  database metadata._project_id              = %q\n"+
			"\n"+
			"The git-tracked identity does not match the database stamp. "+
			"The database may belong to a different rig, or the identity "+
			"file may have been changed without re-stamping the database. "+
			"Inspect both values and resolve manually before reconnecting.",
		l1, l3,
	)
}

func formatCanonicalMismatchError(scopeRoot, l0, otherLayer, otherID string) error {
	return fmt.Errorf(
		"canonical identity mismatch for %s: city.toml identity_map says %s, %s says %s; needs human triage. "+
			"If the rig was deliberately re-minted or re-added, update its city.toml [identity_map] entry to %s; "+
			"if the identity was lost, restore the database that carries %s before opening this scope",
		scopeRoot, l0, otherLayer, otherID, otherID, l0)
}

func formatLegacyL2L3MismatchError(l2, l3 string) error {
	return fmt.Errorf(
		"LEGACY PROJECT IDENTITY MISMATCH — refusing to connect:\n"+
			"  metadata.json project_id      = %q\n"+
			"  database metadata._project_id  = %q\n"+
			"\n"+
			"This rig predates the canonical "+projectIdentityDisplayPath+" file. "+
			"The two legacy storage layers disagree, so we cannot safely "+
			"seed the canonical layer from either one. Inspect both values "+
			"and decide which is correct, then create "+projectIdentityDisplayPath+" "+
			"with the chosen value to unblock reconcile.",
		l2, l3,
	)
}

// managedDoltOpenDatabase returns the shared pooled *sql.DB for a managed
// Dolt database. The handle is owned by internal/doltpool — callers must
// NOT Close it. The previous per-call sql.Open+Close pattern here was the
// 2,618-TIME_WAIT hotspot (city-scale plan item 1.2).
func managedDoltOpenDatabase(host, port, user, database string) (*sql.DB, error) {
	host = managedDoltConnectHost(host)
	port = strings.TrimSpace(port)
	if port == "" {
		return nil, fmt.Errorf("missing port")
	}
	user = strings.TrimSpace(user)
	if user == "" {
		user = "root"
	}
	database = strings.TrimSpace(database)
	if database == "" {
		return nil, fmt.Errorf("missing database")
	}
	return doltpool.Open(host, port, user, managedDoltPassword(), database)
}

// identitySessionDialsThroughProxy reports whether an identity session for
// target must dial through its scope's bd proxy root. Only a local
// proxied-server binding resolves to the proxy's own data port, which serves
// only a BDPROXY1-authenticated connection. An externally bound proxied scope
// resolves to its external Dolt upstream (the sidecar's external block), a
// plain MySQL server that must not be sent the proxy hello; a socket target is
// dialed by its socket.
func identitySessionDialsThroughProxy(target contract.DoltConnectionTarget) bool {
	return target.Socket == "" && !target.External &&
		strings.EqualFold(strings.TrimSpace(target.DoltMode), "proxied-server")
}

// providerOwnedProxyDriverTimeout is the driver-level socket deadline for a
// proxied identity session. It sits above the 5s context budget
// ensureManagedDoltProjectIDAtTarget carries, so the context ends a slow
// session and this is only the backstop.
const providerOwnedProxyDriverTimeout = 10 * time.Second

// providerOwnedProxyOpenDatabase opens a private *sql.DB, which the caller
// closes, against a bd proxy's data port for one scope. Every connection is
// dialed by beadslib.DialProxyData under the proxy root
// proxyendpoint.ProviderRoot resolves for scopeRoot: the data port requires
// the BDPROXY1 hello before any MySQL byte, and a plain MySQL dial stalls
// until the caller's deadline. bd's library reads the proxy secret; gc never
// does. The handle stays out of internal/doltpool because bd's idle watcher
// counts every open connection, and a pooled idle one would defer the proxy's
// retirement.
func providerOwnedProxyOpenDatabase(scopeRoot, host, port, user, database string) (*sql.DB, error) {
	root, err := proxyendpoint.ProviderRoot(scopeRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve provider-owned proxy root for %s: %w", scopeRoot, err)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		host = proxyendpoint.Host
	}
	portNum, err := strconv.Atoi(strings.TrimSpace(port))
	if err != nil || portNum <= 0 {
		return nil, fmt.Errorf("invalid proxy data port %q for %s", port, scopeRoot)
	}
	user = strings.TrimSpace(user)
	if user == "" {
		user = "root"
	}
	database = strings.TrimSpace(database)
	if database == "" {
		return nil, fmt.Errorf("missing database")
	}
	cfg := mysql.NewConfig()
	cfg.User = user
	cfg.Passwd = managedDoltPassword()
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, strconv.Itoa(portNum))
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return beadslib.DialProxyData(ctx, root, host, portNum)
	}
	cfg.DBName = database
	cfg.Timeout = providerOwnedProxyDriverTimeout
	cfg.ReadTimeout = providerOwnedProxyDriverTimeout
	cfg.WriteTimeout = providerOwnedProxyDriverTimeout
	cfg.AllowNativePasswords = true
	cfg.ParseTime = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("opening proxied dolt connection to %s/%s: %w", cfg.Addr, database, err)
	}
	return sql.OpenDB(connector), nil
}

func managedDoltOpenDatabaseSocket(socket, user, database string) (*sql.DB, error) {
	socket = strings.TrimSpace(socket)
	if socket == "" {
		return nil, fmt.Errorf("missing socket")
	}
	user = strings.TrimSpace(user)
	if user == "" {
		user = "root"
	}
	database = strings.TrimSpace(database)
	if database == "" {
		return nil, fmt.Errorf("missing database")
	}
	return doltpool.OpenSocket(socket, user, managedDoltPassword(), database)
}

func readManagedMetadataProjectID(metadataPath string) (string, error) {
	data, err := os.ReadFile(metadataPath)
	if err != nil {
		return "", err
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", fmt.Errorf("parse metadata %s: %w", metadataPath, err)
	}
	raw, ok := meta["project_id"]
	if !ok || raw == nil {
		return "", nil
	}
	switch value := raw.(type) {
	case string:
		return strings.TrimSpace(value), nil
	default:
		projectID := strings.TrimSpace(fmt.Sprint(value))
		if projectID == "" || projectID == "<nil>" || strings.EqualFold(projectID, "null") {
			return "", nil
		}
		return projectID, nil
	}
}

func writeManagedMetadataProjectID(metadataPath, projectID string) (bool, error) {
	data, err := os.ReadFile(metadataPath)
	if err != nil {
		return false, err
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		return false, fmt.Errorf("parse metadata %s: %w", metadataPath, err)
	}
	if strings.TrimSpace(fmt.Sprint(meta["project_id"])) == projectID {
		return false, nil
	}
	meta["project_id"] = projectID
	encoded, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return false, err
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(metadataPath, encoded, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func seedDatabaseProjectID(ctx context.Context, db *sql.DB, projectID string) (bool, error) {
	existing, ok, err := readDatabaseProjectID(ctx, db)
	if err != nil {
		return false, err
	}
	if ok {
		if existing != projectID {
			return false, fmt.Errorf("database _project_id %q does not match desired %q", existing, projectID)
		}
		return false, nil
	}
	if err := ensureDatabaseMetadataTable(ctx, db); err != nil {
		return false, err
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO metadata (`key`, value) VALUES ('_project_id', ?) ON DUPLICATE KEY UPDATE value = VALUES(value)", projectID); err != nil {
		return false, fmt.Errorf("seed database _project_id: %w", err)
	}
	return true, nil
}

func ensureDatabaseMetadataTable(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS metadata (`key` VARCHAR(255) PRIMARY KEY, value LONGTEXT)")
	if err != nil {
		return fmt.Errorf("ensure metadata table: %w", err)
	}
	return nil
}

func generateLocalProjectID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "gc-local-" + hex.EncodeToString(buf), nil
}
