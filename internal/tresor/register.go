package tresor

// Register makes a bot reachable: it ensures Tresor has a rule that routes the
// bot's alias into this Sun.
//
// It is written to be safe to press twice, and to explain what it did. A bot whose
// alias Tresor does not route is not broken in an obvious way -- it exists, appears
// in the dashboard, accepts messages, and answers with no instructions and no
// memory because Tresor sent the request straight to the model. Diagnosing that
// from the outside is miserable, so the report matters as much as the change.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// Request describes what to register.
type Request struct {
	// Alias is the bot's alias, which must equal the model name Tresor routes on.
	Alias string
	// PipelineJSON is the bridge pipeline used if a rule has to be created. It is
	// supplied by the caller so the service token and Sun URL live in one place.
	PipelineJSON string
	// DryRun reports what would change without writing anything.
	DryRun bool
}

// Step is one thing that was done, or would be done.
type Step struct {
	// Action is "created", "updated", "ok", or "blocked".
	Action string `json:"action"`
	// Detail is a sentence an operator can read.
	Detail string `json:"detail"`
}

// Report is the outcome of a registration.
type Report struct {
	// OK is true when the bot is reachable at the end, or would be after a dry run.
	OK bool `json:"ok"`
	// Changed is true when Tresor's configuration was written to.
	Changed bool `json:"changed"`
	// DryRun echoes the request so a caller cannot mistake a preview for a change.
	DryRun bool   `json:"dry_run"`
	RuleID string `json:"rule_id,omitempty"`
	Steps  []Step `json:"steps"`
}

// Register ensures the alias is routed.
func (c *Client) Register(ctx context.Context, req Request) (Report, error) {
	report := Report{DryRun: req.DryRun, Steps: []Step{}}
	if req.Alias == "" {
		return report, fmt.Errorf("a bot alias is required")
	}

	// The plugin first: without it, a correct rule still routes to a plugin that
	// cannot answer.
	installed, err := c.PluginInstalled(ctx)
	if err != nil {
		return report, err
	}
	if !installed {
		// Installing a plugin is a separate operator action (its own CLI), so this is
		// reported rather than attempted: silently doing nothing here would leave the
		// operator believing the bot was made reachable.
		report.Steps = append(report.Steps, Step{Action: "blocked", Detail: "the " + BridgePluginID + " plugin is not installed in Tresor; install it, then register this bot again"})
		return report, nil
	}
	report.Steps = append(report.Steps, Step{Action: "ok", Detail: "the " + BridgePluginID + " plugin is installed and active"})

	rule, found, err := c.BridgeRule(ctx)
	if err != nil {
		return report, err
	}
	if !found {
		if req.DryRun {
			report.Steps = append(report.Steps, Step{Action: "created", Detail: fmt.Sprintf("would create a %q rule routing %s", RuleName, req.Alias)})
			report.OK = true
			return report, nil
		}
		if req.PipelineJSON == "" {
			return report, fmt.Errorf("no rule for %s exists and no pipeline was supplied to create one", BridgePluginID)
		}
		created, err := c.CreateBridgeRule(ctx, req.Alias, req.PipelineJSON)
		if err != nil {
			return report, err
		}
		report.RuleID = created.ID
		report.Changed = true
		report.OK = true
		report.Steps = append(report.Steps, Step{Action: "created", Detail: fmt.Sprintf("created rule %s routing %s", created.Name, req.Alias)})
		return report, nil
	}
	report.RuleID = rule.ID
	if rule.HasModel(req.Alias) {
		report.Steps = append(report.Steps, Step{Action: "ok", Detail: fmt.Sprintf("rule %s already routes %s", rule.Name, req.Alias)})
		report.OK = true
		return report, nil
	}
	if req.DryRun {
		report.Steps = append(report.Steps, Step{Action: "updated", Detail: fmt.Sprintf("would add %s to rule %s", req.Alias, rule.Name)})
		report.OK = true
		return report, nil
	}
	updated, err := c.AddModel(ctx, rule, req.Alias)
	if err != nil {
		return report, err
	}
	report.RuleID = updated.ID
	report.Changed = true
	report.OK = true
	report.Steps = append(report.Steps, Step{Action: "updated", Detail: fmt.Sprintf("added %s to rule %s", req.Alias, updated.Name)})
	return report, nil
}

// PipelineJSON builds the bridge pipeline a newly created rule needs.
//
// The field names are the bridge plugin's own configuration names, which differ
// from Sun's: the plugin calls the service token "token" and Sun calls it
// integration_token. Getting this backwards produces a rule that looks correct and
// authenticates every call as anonymous, so it is built in one place from values
// the operator already configured rather than written out by hand.
func PipelineJSON(sunURL, integrationToken, controlToken string) (string, error) {
	if sunURL == "" || integrationToken == "" || controlToken == "" {
		return "", errors.New("tresor: the bridge pipeline needs a Sun URL and both tokens")
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	steps := []map[string]any{{
		"id":        id.String(),
		"plugin_id": BridgePluginID,
		"config": map[string]string{
			"url":           sunURL,
			"token":         integrationToken,
			"control_token": controlToken,
		},
	}}
	raw, err := json.Marshal(steps)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
