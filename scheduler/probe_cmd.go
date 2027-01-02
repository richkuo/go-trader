package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
)

func probePythonContracts(set pythonContractSet) error {
	for _, line := range set.lines() {
		fmt.Println(line)
	}
	required := set.list(pythonContractRequired)
	if currentPythonInterpreter() == pythonInterpreterAbsent {
		fmt.Printf("probe: %s is not installed; this command cannot see a Python route that depends on the service environment or on the saved state\n", pythonInterpreterPath)
		if len(required) > 0 {
			return pythonInterpreterProblem(required)
		}
		for _, c := range set.list(pythonContractOptional) {
			fmt.Printf("probe: disabled without %s: %s (%s)\n", pythonInterpreterPath, c.Key.Operation, c.Key.Script)
		}
		return nil
	}
	if currentPythonInterpreter() == pythonInterpreterUnusable && len(required) > 0 {
		return pythonInterpreterProblem(required)
	}
	if err := runPythonInterpreterCheck(); err != nil {
		return err
	}
	for _, use := range []pythonContractUse{pythonContractRequired, pythonContractOptional} {
		if err := checkPythonContracts(set.list(use)); err != nil {
			return err
		}
	}
	return nil
}

func runProbe(args []string) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	deploymentConfig := fs.String("deployment-config", "", "Persistent config path that names the shared weight owner when --config is a staged copy (identity only; never read)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	identity := *configPath
	if *deploymentConfig != "" {
		identity = *deploymentConfig
	}

	if role, roleErr := peekConfigRole(*configPath); roleErr == nil && role == configRoleFeed {
		return runFeedProbe(*configPath, identity)
	}

	cfg, err := LoadConfigForProbeAdmission(*configPath, regimeSideProbeAdmissionEnforced())
	if err != nil {
		fmt.Fprintf(os.Stderr, "probe: failed to load config %s: %v\n", *configPath, err)
		return 1
	}

	holdPythonStatusToken(cfg)
	if err := probePythonContracts(pythonContractsForConfig(cfg)); err != nil {
		fmt.Fprintf(os.Stderr, "probe: %s\n", cleanPythonDetail(err.Error()))
		return ExitProbeFailure
	}
	if policy := cfg.MarketFeedWeightBudget.budget().weightPolicy(); policy != nil && cfg.marketFeedWebsocketEnabled() {
		if !printFeedAuthorityForecast(feedAuthorityRoleEmbedded, identity, policy) {
			return ExitProbeFailure
		}
	} else if slices.ContainsFunc(cfg.Strategies, func(sc StrategyConfig) bool { return sc.Platform == "hyperliquid" }) {
		for _, line := range forecastHLWeightMembership(feedMemberKindScheduler) {
			fmt.Printf("probe: %s\n", line)
		}
	}

	fmt.Printf("probe: OK (%d unique check scripts, version=%s)\n", len(uniqueCheckScripts(cfg)), Version)
	return 0
}
