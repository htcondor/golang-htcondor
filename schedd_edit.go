package htcondor

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// Common immutable attributes that cannot be changed after job submission
// Based on HTCondor's SYSTEM_IMMUTABLE_JOB_ATTRS configuration
var defaultImmutableAttrs = map[string]bool{
	"ClusterId":            true,
	"ProcId":               true,
	"Owner":                true,
	"User":                 true,
	"QDate":                true,
	"CompletionDate":       true,
	"JobStartDate":         true,
	"JobCurrentStartDate":  true,
	"EnteredCurrentStatus": true,
	"GlobalJobId":          true,
	"Submitter":            true,
}

// Common protected attributes that can only be changed by queue superusers
// Based on HTCondor's PROTECTED_JOB_ATTRS configuration
var defaultProtectedAttrs = map[string]bool{
	"AccountingGroup":       true,
	"AcctGroup":             true,
	"AcctGroupUser":         true,
	"NiceUser":              true,
	"ConcurrencyLimits":     true,
	"JobPrio":               true,
	"PostJobPrio1":          true,
	"PostJobPrio2":          true,
	"JobStatus":             true,
	"HoldReason":            true,
	"HoldReasonCode":        true,
	"HoldReasonSubCode":     true,
	"LastHoldReason":        true,
	"LastHoldReasonCode":    true,
	"LastHoldReasonSubCode": true,
	"ReleaseReason":         true,
	"RemoveReason":          true,
	"NumJobStarts":          true,
	"NumShadowStarts":       true,
}

func init() {
	// The tables are spelled as HTCondor spells the attributes; they are
	// looked up by attrKey.
	defaultImmutableAttrs = byAttrKey(defaultImmutableAttrs)
	defaultProtectedAttrs = byAttrKey(defaultProtectedAttrs)
}

func byAttrKey(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[attrKey(k)] = v
	}
	return out
}

// attrKey is an attribute name as the immutable and protected tables
// hold it.
func attrKey(name string) string { return strings.ToLower(name) }

// EditJobOptions contains options for editing jobs
type EditJobOptions struct {
	// AllowProtectedAttrs allows editing of protected attributes (requires superuser privileges)
	AllowProtectedAttrs bool

	// Force allows editing even if some validations fail (use with caution)
	Force bool
}

// ValidateAttributeForEdit checks if an attribute can be edited
// Returns an error if the attribute is immutable or protected (when not allowed)
func ValidateAttributeForEdit(attrName string, opts *EditJobOptions) error {
	if opts == nil {
		opts = &EditJobOptions{}
	}

	// Attribute names are case-insensitive, as ClassAds' are.
	key := attrKey(attrName)

	// Check if attribute is immutable
	if defaultImmutableAttrs[key] {
		return fmt.Errorf("attribute %s is immutable and cannot be changed", attrName)
	}

	// Check if attribute is protected and we're not allowing protected changes
	if !opts.AllowProtectedAttrs && defaultProtectedAttrs[key] {
		return fmt.Errorf("attribute %s is protected and can only be changed by queue superusers", attrName)
	}

	return nil
}

// EditJob edits attributes of an existing job
// This opens a QMGMT connection, edits the specified attributes, and commits the changes.
//
// Each value is ClassAd expression text in the old syntax, as condor_qedit
// takes it, and is sent unchanged: in a string literal a backslash is an
// ordinary character unless a double quote follows it, so `"C:\temp"` sets
// the string C:\temp. QuoteSetAttributeString writes a string value this way.
func (s *Schedd) EditJob(ctx context.Context, clusterID, procID int, attributes map[string]string, opts *EditJobOptions) error {
	if opts == nil {
		opts = &EditJobOptions{}
	}
	if err := checkEditProject(ctx, attributes); err != nil {
		return err
	}

	// Validate all attributes before making changes
	if !opts.Force {
		for attrName := range attributes {
			if err := ValidateAttributeForEdit(attrName, opts); err != nil {
				return err
			}
		}
	}

	// Open QMGMT connection
	// Note: NewQmgmtConnection automatically starts a transaction via GetCapabilities
	qmgmt, err := newQmgmtConnection(ctx, s.cfg, s.address)
	if err != nil {
		return fmt.Errorf("failed to open QMGMT connection: %w", err)
	}
	defer func() {
		if err := qmgmt.Close(); err != nil {
			log.Printf("Failed to close QMGMT connection: %v", err)
		}
	}()

	// Set attributes (transaction is already started by GetCapabilities)
	for attrName, attrValue := range attributes {
		if err := qmgmt.SetAttribute(ctx, clusterID, procID, attrName, attrValue, 0); err != nil {
			// Try to abort transaction on error
			_ = qmgmt.AbortTransaction(ctx)
			return fmt.Errorf("failed to set attribute %s: %w", attrName, err)
		}
	}

	// Commit transaction
	if err := qmgmt.CommitTransaction(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// EditJobByID is a convenience method that parses a job ID string (e.g., "123.0")
// and calls EditJob
func (s *Schedd) EditJobByID(ctx context.Context, jobID string, attributes map[string]string, opts *EditJobOptions) error {
	parts := strings.Split(jobID, ".")
	if len(parts) != 2 {
		return fmt.Errorf("invalid job ID format: %s (expected cluster.proc)", jobID)
	}

	var clusterID, procID int
	if _, err := fmt.Sscanf(parts[0], "%d", &clusterID); err != nil {
		return fmt.Errorf("invalid cluster ID: %s", parts[0])
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &procID); err != nil {
		return fmt.Errorf("invalid proc ID: %s", parts[1])
	}

	return s.EditJob(ctx, clusterID, procID, attributes, opts)
}

// EditJobs edits attributes for multiple jobs matching a constraint
// This is more efficient than calling EditJob multiple times as it uses a single transaction.
// Attribute values are old-syntax ClassAd text, as for EditJob.
func (s *Schedd) EditJobs(ctx context.Context, constraint string, attributes map[string]string, opts *EditJobOptions) (int, error) {
	if opts == nil {
		opts = &EditJobOptions{}
	}
	if err := checkEditProject(ctx, attributes); err != nil {
		return 0, err
	}

	// Validate all attributes before making changes
	if !opts.Force {
		for attrName := range attributes {
			if err := ValidateAttributeForEdit(attrName, opts); err != nil {
				return 0, err
			}
		}
	}

	// Query jobs matching the constraint to get their IDs
	projection := []string{"ClusterId", "ProcId"}
	ads, err := s.Query(ctx, constraint, projection)
	if err != nil {
		return 0, fmt.Errorf("failed to query jobs: %w", err)
	}

	if len(ads) == 0 {
		return 0, nil
	}

	// Open QMGMT connection
	// Note: NewQmgmtConnection automatically starts a transaction via GetCapabilities
	qmgmt, err := newQmgmtConnection(ctx, s.cfg, s.address)
	if err != nil {
		return 0, fmt.Errorf("failed to open QMGMT connection: %w", err)
	}
	defer func() {
		if err := qmgmt.Close(); err != nil {
			log.Printf("Failed to close QMGMT connection: %v", err)
		}
	}()

	// Edit each job (transaction is already started by GetCapabilities)
	jobsEdited := 0
	for _, ad := range ads {
		// Use EvaluateAttrInt to get attribute values
		clusterInt, ok := ad.EvaluateAttrInt("ClusterId")
		if !ok {
			_ = qmgmt.AbortTransaction(ctx)
			return jobsEdited, fmt.Errorf("failed to get ClusterId from job ad")
		}

		procInt, ok := ad.EvaluateAttrInt("ProcId")
		if !ok {
			_ = qmgmt.AbortTransaction(ctx)
			return jobsEdited, fmt.Errorf("failed to get ProcId from job ad")
		}

		// Set attributes for this job
		for attrName, attrValue := range attributes {
			if err := qmgmt.SetAttribute(ctx, int(clusterInt), int(procInt), attrName, attrValue, 0); err != nil {
				_ = qmgmt.AbortTransaction(ctx)
				return jobsEdited, fmt.Errorf("failed to set attribute %s for job %d.%d: %w",
					attrName, clusterInt, procInt, err)
			}
		}
		jobsEdited++
	}

	// Commit transaction
	if err := qmgmt.CommitTransaction(ctx); err != nil {
		return jobsEdited, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return jobsEdited, nil
}

// EditJobAttributes edits attributes using ClassAd values instead of strings
// This is useful when you need to set complex ClassAd expressions or values
func (s *Schedd) EditJobAttributes(ctx context.Context, clusterID, procID int, attributes *classad.ClassAd, opts *EditJobOptions) error {
	if opts == nil {
		opts = &EditJobOptions{}
	}

	// Convert ClassAd to string map for validation and setting
	attrMap := make(map[string]string)
	for _, attrName := range attributes.GetAttributes() {
		// Validate before adding
		if !opts.Force {
			if err := ValidateAttributeForEdit(attrName, opts); err != nil {
				return err
			}
		}

		// Get the value and convert to string representation
		val := attributes.EvaluateAttr(attrName)

		// Convert the value to SetAttribute text: old ClassAd syntax.
		var valueStr string
		//nolint:gocritic // if-else chain is clearer than switch for type checking
		if val.IsString() {
			str, _ := val.StringValue()
			valueStr = QuoteSetAttributeString(str)
		} else if val.IsInteger() {
			i, _ := val.IntValue()
			valueStr = fmt.Sprintf("%d", i)
		} else if val.IsReal() {
			r, _ := val.RealValue()
			lit := classad.New()
			lit.InsertAttrFloat("v", r)
			expr, _ := lit.Lookup("v")
			valueStr = setAttributeText(expr)
		} else if val.IsBool() {
			b, _ := val.BoolValue()
			valueStr = fmt.Sprintf("%t", b)
		} else {
			// For complex types, convert to string
			valueStr = fmt.Sprintf("%v", val)
		}

		attrMap[attrName] = valueStr
	}

	return s.EditJob(ctx, clusterID, procID, attrMap, opts)
}
