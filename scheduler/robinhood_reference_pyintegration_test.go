//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	robinhoodResolveScript            = robinhoodCheckScript
	robinhoodReferencePositionsScript = "shared_scripts/fetch_robinhood_positions.py"
)

type RobinhoodOptionPricer struct {
	script string
	run    optionMarksRunner
}

func NewRobinhoodOptionPricer() *RobinhoodOptionPricer {
	return &RobinhoodOptionPricer{script: optionMarksScript, run: runPythonReadOnlyWithStdin}
}

func (p *RobinhoodOptionPricer) Name() string { return "robinhood" }

func (p *RobinhoodOptionPricer) Refresh(reqs []optionLegRequest, refreshAt time.Time) []optionLegReply {
	return runOptionMarksBatch("robinhood", p.script, p.run, reqs, refreshAt, false, robinhoodOptionMarkReply)
}

func runRobinhoodReference(script string, args []string, stdin []byte) ([]byte, []byte, error) {
	credentials := map[string]string{}
	for _, name := range []string{"ROBINHOOD_PASSWORD", "ROBINHOOD_TOTP_SECRET"} {
		credentials[name] = os.Getenv(name)
	}
	return spawnPythonProcessWithEnv(context.Background(), script, args, stdin, robinhoodOrderScriptTimeout, credentials)
}

func runRobinhoodReferenceJSON(out any, script string, args []string, stdin []byte) (string, error) {
	stdout, stderr, _ := runRobinhoodReference(script, args, stdin)
	return string(stderr), json.Unmarshal(stdout, out)
}

func parseRobinhoodOrderOutput(stdout []byte, stderrStr string, runErr error) (*RobinhoodExecuteResult, string, error) {
	var result RobinhoodExecuteResult
	parseErr := json.Unmarshal(stdout, &result)
	if parseErr == nil {
		result.BuySizing, result.SellPrice, result.EchoProblems = decodeRobinhoodPricingEchoes(result.BuySizingRaw, result.SellPriceRaw)
	}
	var timeoutErr *pythonScriptTimeoutError
	switch {
	case errors.As(runErr, &timeoutErr):
		return nil, stderrStr, fmt.Errorf("order script killed: %w (stderr: %s)", runErr, stderrStr)
	case parseErr != nil:
		return nil, stderrStr, fmt.Errorf("parse order output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	case runErr != nil:
		return &result, stderrStr, fmt.Errorf("order script exit: %w (error: %s)", runErr, result.Error)
	}
	return &result, stderrStr, nil
}

func RunRobinhoodExecute(script, symbol, side string, amountUSD, quantity float64, refID string, sell RobinhoodSellArgs) (*RobinhoodExecuteResult, string, error) {
	args := []string{
		"--execute",
		fmt.Sprintf("--symbol=%s", symbol),
		fmt.Sprintf("--side=%s", side),
		"--mode=live",
		"--ref-id=" + refID,
		fmt.Sprintf("--budget-ms=%d", robinhoodOrderBudgetMs()),
	}
	if side == "buy" {
		args = append(args, fmt.Sprintf("--amount_usd=%s", strconv.FormatFloat(amountUSD, 'f', -1, 64)))
	} else {
		args = append(args, fmt.Sprintf("--quantity=%s", strconv.FormatFloat(quantity, 'f', -1, 64)))
		closeKind := robinhoodCloseKindPartial
		if sell.CloseKind == robinhoodCloseKindWhole {
			closeKind = robinhoodCloseKindWhole
		}
		args = append(args, "--close-kind="+closeKind)
		if sell.SoleOwner {
			args = append(args, "--sole-owner")
		}
	}
	if sell.ExpectedAccountID != "" {
		args = append(args, "--expected-account-id="+sell.ExpectedAccountID)
	}
	stdout, stderr, runErr := runRobinhoodReference(script, args, nil)
	return parseRobinhoodOrderOutput(stdout, string(stderr), runErr)
}

func robinhoodResolveArgs(req RobinhoodResolveRequest) []string {
	args := []string{
		"--resolve-order",
		"--symbol=" + req.Symbol,
		"--side=" + req.Side,
		"--ref-id=" + req.RefID,
		fmt.Sprintf("--budget-ms=%d", robinhoodOrderBudgetMs()),
		fmt.Sprintf("--submitted-after-ms=%d", req.SubmittedAfterMs),
		fmt.Sprintf("--submitted-before-ms=%d", req.SubmittedBeforeMs),
		"--mode=live",
	}
	if req.OrderID != "" {
		args = append(args, "--order-id="+req.OrderID)
	}
	if req.RequestedQuantity > 0 && !math.IsInf(req.RequestedQuantity, 0) {
		args = append(args, "--requested-quantity="+strconv.FormatFloat(req.RequestedQuantity, 'f', -1, 64))
	}
	if req.ExpectedAccountID != "" {
		args = append(args, "--expected-account-id="+req.ExpectedAccountID)
	}
	if req.CancelOpen {
		args = append(args, "--cancel-open")
	}
	if req.VerifyFields {
		args = append(args, "--verify-order-fields")
	}
	return args
}

func RunRobinhoodResolveOrder(script string, req RobinhoodResolveRequest) (*RobinhoodExecuteResult, string, error) {
	stdout, stderr, runErr := runRobinhoodReference(script, robinhoodResolveArgs(req), nil)
	return parseRobinhoodOrderOutput(stdout, string(stderr), runErr)
}

func RunRobinhoodClose(script, symbol, refID string, quantity float64, expectedAccountID string) (*RobinhoodCloseResult, string, error) {
	if !(quantity > 0) || math.IsInf(quantity, 0) {
		return nil, "", fmt.Errorf("the close quantity %v is not a finite positive number; no order was sent", quantity)
	}
	if strings.TrimSpace(expectedAccountID) == "" {
		return nil, "", fmt.Errorf("the close has no expected Robinhood account id; no order was sent")
	}
	args := []string{
		fmt.Sprintf("--symbol=%s", symbol),
		"--mode=live",
		"--quantity=" + strconv.FormatFloat(quantity, 'f', -1, 64),
		fmt.Sprintf("--budget-ms=%d", robinhoodOrderBudgetMs()),
	}
	if refID != "" {
		args = append(args, "--ref-id="+refID)
	}
	args = append(args, "--expected-account-id="+expectedAccountID)
	stdout, stderr, runErr := runRobinhoodReference(script, args, nil)
	result, stderrStr, err := parseRobinhoodCloseOutput(stdout, string(stderr), runErr)
	if result != nil {
		result.RunErr = runErr
	}
	return result, stderrStr, err
}

func parseRobinhoodCloseOutput(stdout []byte, stderrStr string, runErr error) (*RobinhoodCloseResult, string, error) {
	var result RobinhoodCloseResult
	parseErr := json.Unmarshal(stdout, &result)
	if parseErr == nil {
		_, result.SellPrice, result.EchoProblems = decodeRobinhoodPricingEchoes(nil, result.SellPriceRaw)
	}
	var timeoutErr *pythonScriptTimeoutError

	switch {
	case errors.As(runErr, &timeoutErr):
		return nil, stderrStr, fmt.Errorf("close script killed: %w (stderr: %s)", runErr, stderrStr)

	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("close failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("close subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse close output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}

func RunRobinhoodFetchPositions(script string) (*RobinhoodPositionsResult, string, error) {
	stdout, stderr, runErr := runRobinhoodReference(script, nil, nil)
	return parseRobinhoodPositionsOutput(stdout, string(stderr), runErr)
}

func parseRobinhoodPositionsOutput(stdout []byte, stderrStr string, runErr error) (*RobinhoodPositionsResult, string, error) {
	var result RobinhoodPositionsResult
	parseErr := json.Unmarshal(stdout, &result)

	switch {
	case runErr == nil && parseErr == nil && result.Error == "":
		return &result, stderrStr, nil

	case runErr == nil && parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions reported error despite exit 0: %s", result.Error)

	case parseErr == nil && result.Error != "":
		return &result, stderrStr, fmt.Errorf("fetch positions failed: %s", result.Error)

	case parseErr == nil && runErr != nil:
		return &result, stderrStr, fmt.Errorf("fetch positions subprocess exit %v with no error field (stderr: %s)", runErr, stderrStr)

	default:
		return nil, stderrStr, fmt.Errorf("parse positions output: %v (run err: %v, stdout: %s)", parseErr, runErr, string(stdout))
	}
}
