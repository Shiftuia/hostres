package acceptance_test

// Structure of the capability specs under openspec/specs (pinned rule 10): one id per requirement, one case per
// scenario, and every scenario names acceptance tests that exist. The floors below are the requirement ids and
// scenario test names the specs carried before the one-case split, so the split loses neither. Plain string scans,
// no regex.

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// specRequirementIDFloor lists every id a requirement header carried before the split; each stays in exactly one
// header.
var specRequirementIDFloor = strings.Fields(`
INV-1 INV-2 INV-3 INV-4 INV-5 INV-6 INV-7 INV-8 INV-9 INV-10 INV-11 INV-12 INV-13 INV-14 INV-15 INV-16 INV-17
INV-18 INV-19 INV-20 INV-21
FR-1 FR-2 FR-3 FR-4 FR-5 FR-6 FR-7 FR-8 FR-9 FR-10 FR-11 FR-12 FR-13 FR-14 FR-15 FR-16 FR-17 FR-18 FR-19 FR-20
FR-21 FR-22 FR-23 FR-24 FR-25 FR-26 FR-27 FR-30 FR-31 FR-32 FR-33 FR-34 FR-35 FR-36 FR-37 FR-38 FR-39 FR-40
FR-41 FR-42 FR-43 FR-44 FR-45 FR-46 FR-47 FR-48 FR-49 FR-50 FR-51 FR-52 FR-60 FR-61 FR-62 FR-63 FR-64 FR-65
FR-66 FR-67 FR-68 FR-70 FR-71 FR-72 FR-73 FR-74 FR-75 FR-76 FR-77 FR-78 FR-79 FR-85 FR-86 FR-87 FR-88 FR-89
FR-90 FR-91 FR-92 FR-96 FR-97 FR-98 FR-99
NFR-1 NFR-2 NFR-3 NFR-5 NFR-6 NFR-7 NFR-8 NFR-10 NFR-11 NFR-12 NFR-13 NFR-14 NFR-15 NFR-17 NFR-18
`)

// specScenarioTestFloor lists every test a scenario header named before the split; each is still named by at
// least one scenario.
var specScenarioTestFloor = strings.Fields(`
TestAdmissionWaitsForReadableMeminfo TestArbitraryTenantWithTokenFile TestCLIOperatorErrors
TestCLIPauseResumeAndSwitch TestCLIRunHelpEnvironment TestCLIStatusAndMetrics TestCPUCapacityNoOvercommit
TestCallsBeforePhaseACommitAnswerRecovering TestCancelledPreparationRetainsChargeUntilCleanup
TestCgroupGrantAndSliceShape TestCgroupOnePreparationAtATime TestClientCursorUnknownAfterRestore
TestClientResumeSessionAfterRestart TestClientRetryAfterDelivery TestClientTypedErrors TestClientUnavailable
TestConfigRequiresMode TestConfirmRejectsTheExactSlicePath TestConfirmedPayloadDrainsOnTerminalRequest
TestContractLeafExportsWireFacts TestContractManifestGate TestContractManifestGateRequiresVersionBump
TestCrashOnlyFailedCommit TestDDLUsesNoPatternMatching TestDaemonLogsJSONLines TestDaemonRejectsInvalidConfig
TestDaemonServesAndRestarts TestDaemonWatchdog TestDrainAndHoldAlerts TestEligibleWaitLiveAndNeverNegative
TestEnforcementFailedLeaseIsCorrectedOnRestart TestEnforcementFailedLeaseRetriesOncePerStartAndTenMinuteReconcile
TestEnqueueRules TestEventSeveritiesMatchArchitecture TestEventStreamAndCursor TestEveryErrorCodeIsReachable
TestExclusiveGPU TestExecArgvAndEnv TestExecKeepsIgnoredSignalsIgnored TestExecSupervisesItsCommand
TestExpiryReportedDuringRecoverySurvivesAnotherRestart TestFailedLimitCorrectionRefusesOnlyAffectedLease
TestFailedRunUnitsAreReset TestFirstFitPassesABlockedRequest TestFirstSteadyStatePassReleasesEveryEmptyDrain
TestFoldsAreCadenceIndependent TestFreeActorOnAdminAPI TestGPUAbsentWaiterIsNeverGranted TestGPULockDelaySlotsOnly
TestGPUScanReportsUnleasedHolders TestGrantP99DuringCloseAndRescan TestHealthAcceptsWireVersionOneWithContentVersionTwo
TestInjectedCommitFailureLeavesNothingVisible TestInputMustBeOneJSONObject TestInteractiveTenantLimit
TestInvalidExamplesRejected TestLegacyLeaseMemoryHighCleared TestLiveReconcileOrphans TestLongPollOnRev
TestManagerRestartReset TestMemThrottledOnce TestMemoryBudgetAndLiveFloor
TestMigration0002UpgradeQueryPlansAndSummaryCaps TestMigration0003BackfillsEnforcementErrorLeaseID
TestMigration0003KeepsEventsAppendOnly TestMigrationsUpDownUp TestNoGoFileImportsRegexp TestOnlyStoreOpensTheDatabase
TestOrphanKeepsCapacityCharge TestPauseSwitch TestPeerExitCgroup TestPeerExitDuringRecovery
TestPeerVerificationFailsClosed TestPhaseBSliceRule TestPolicyIsPure TestPolicyProperties TestQueueOrderClassThenSeq
TestRealLeaseMemoryOOM TestRecoveryGatesSessionCloseAndTTL TestReleaseKeepsGPUAfterTransientPopulationENOENT
TestReplayIsCanonicalAfterDefaults TestRestartKeepsSessionsAndLeases TestRevoke TestRevokeEmptyDrain
TestRevokeStopsStrays TestRevokedDrainSliceGoneAtReclaim TestRevokedDrainStopFailureIsLoud
TestRevokedStrayStopAcrossRestart TestRoutingErrorsMatchExportedStatuses TestRunCgroup TestRunInherited
TestRunInterruptStopsUnit TestRunInvalidFlags TestRunLeaseLost TestRunRejected TestRunScope
TestRunServiceExitZeroWithoutConfirm TestRunSlots TestRunSlotsConfirmDenied TestRunUnreachable TestRunWaitTimeout
TestS10BackwardWallClockStep TestS11TerminalEventsCarryUsage TestS12LookupByRequestAfterLostSubmit
TestS13ResetReceipt TestS14RestartCloseToTheTimeout TestS14bRepeatedRestarts TestS14cRebootFoldsNothing
TestS14dWallClockStepDuringDowntime TestS15ConfirmWaitsForSliceVerification TestS1NestedRunExits65
TestS1NoNestedAcquisitionCanWait TestS2PostPlacementFencing TestS2eSlotsModeFence TestS3LostDBusReply
TestS4FailedGrantCommit TestS5CancelBySessionAndRequestID TestS6ReplayAfterLostReply
TestS7RequestIDReusedInNewSession TestS8TryOnceBehindAPreparation TestS8bTryOnceThatDoesNotFit
TestS8cEveryPreparationHangs TestS8dOwnPreparationFindsNoSlice TestS8eTimedOutBehindTwoPreparations
TestS9RestartWhileDBusIsDown TestSafeFirstFitAndInteractiveReservation TestSchemaEnumsEqualDDLChecks
TestSchemasUseNoRegexKeyword TestSeamRuleHook TestSecondDaemonOnTheStateDirIsRefused TestSeqNeverReused
TestSessionLifecycle TestSlotsGrant TestSlotsRestartRefusesSurvivingCgroupOrphan TestSlowStrayStopIsNotAFailure
TestStatusMetricsHealthInSlotsMode TestSteadyStateNeverReleasesSliceRepopulatedDuringLaterRead
TestStrayStopAcrossRestart TestStrayStopFailureIsLoud TestStraysOfAClientUnitAreStopped
TestStraysOfAKilledRunAreStopped TestStraysOfAScopeRunAreStopped TestSummaryEndpointValidationAndContract
TestSummaryMathWindowsPercentilesAndGrouping TestTenantLimitedInteractiveRequestReservesNothing
TestTenantNeedsItsTokenFile TestTerminalPopulationRecheckedBeforeFreeingGPU TestTerminalWarningSurvivesUnreadablePSI
TestTypesLeafDepsAreExactlyLeaves TestUIHeaderAndCapacityCards TestUIHeadlineRulesAndPrecedence
TestUILeasesTableBadgesOrderAndSortKeys TestUINotableEventShowsEndedLeaseSource
TestUINotableEventsAndSectionsCollapsed TestUIPartialFailureAndUndecodableReads TestUIRendersPerformNoWrites
TestUIRoutesMethodsAndStrictQuery TestUIScriptProgressiveEnhancementAndRefreshCost
TestUISecurityHeadersMarkupAndRelativeLinks TestUISocketLifecycleAndGates TestUIStylesheetPaletteRoles
TestUnknownEnumValuesRejected TestUnknownMembersRejectedAtEveryDepth TestUnstoppableCleanup
TestValidExamplesDecodeAndRoundTrip TestWaitDigestIgnoresPositionAndETA TestWaitReasonPrecedenceMatchesContract
TestWaitTimeout TestWriterIdleTimeIsNoStall TestWriterStallExtendsActiveSessions TestWritesAreSerialized
`)

// specRequirement is one "### Requirement:" header of a capability spec.
type specRequirement struct {
	where  string // file:line
	header string
	ids    []string
}

// specScenario is one "#### Scenario:" block: its header, the tests it names and its step lines.
type specScenario struct {
	where  string // file:line
	header string
	tests  []string
	whens  []string
	thens  []string
	// order is the sequence of step keywords as written (WHEN, THEN, AND).
	order []string
}

// readCapabilitySpecs parses every openspec/specs/<capability>/spec.md.
func readCapabilitySpecs(t *testing.T) ([]specRequirement, []specScenario) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot, "openspec", "specs", "*", "spec.md"))
	if err != nil {
		t.Fatalf("glob specs: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no capability spec under openspec/specs")
	}
	slices.Sort(files)
	var reqs []specRequirement
	var scens []specScenario
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		rel, _ := filepath.Rel(repoRoot, file)
		rel = filepath.ToSlash(rel)
		var cur *specScenario
		closeScenario := func() {
			if cur != nil {
				scens = append(scens, *cur)
				cur = nil
			}
		}
		for n, line := range strings.Split(string(data), "\n") {
			where := rel + ":" + strconv.Itoa(n+1)
			switch {
			case strings.HasPrefix(line, "#### Scenario:"):
				closeScenario()
				cur = &specScenario{where: where, header: line, tests: scenarioTestNames(line)}
			case strings.HasPrefix(line, "#"):
				closeScenario()
				if strings.HasPrefix(line, "### Requirement:") {
					reqs = append(reqs, specRequirement{where: where, header: line, ids: requirementIDs(line)})
				}
			case cur != nil && strings.HasPrefix(line, "- **WHEN**"):
				cur.whens = append(cur.whens, strings.TrimSpace(strings.TrimPrefix(line, "- **WHEN**")))
				cur.order = append(cur.order, "WHEN")
			case cur != nil && strings.HasPrefix(line, "- **THEN**"):
				cur.thens = append(cur.thens, strings.TrimSpace(strings.TrimPrefix(line, "- **THEN**")))
				cur.order = append(cur.order, "THEN")
			case cur != nil && strings.HasPrefix(line, "- **AND**"):
				cur.order = append(cur.order, "AND")
			}
		}
		closeScenario()
	}
	if len(reqs) == 0 || len(scens) == 0 {
		t.Fatalf("parsed %d requirements and %d scenarios; the spec layout changed", len(reqs), len(scens))
	}
	return reqs, scens
}

// requirementIDs returns the INV-n, FR-n and NFR-n tokens of a requirement header.
func requirementIDs(header string) []string {
	var ids []string
	words := strings.FieldsFunc(header, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-'
	})
	for _, w := range words {
		for _, prefix := range []string{"INV-", "FR-", "NFR-"} {
			num, ok := strings.CutPrefix(w, prefix)
			if ok && num != "" && strings.IndexFunc(num, func(r rune) bool { return r < '0' || r > '9' }) < 0 {
				ids = append(ids, w)
			}
		}
	}
	return ids
}

// scenarioTestNames returns the comma-separated names in the header's trailing parentheses, or nil when the header
// does not end in a parenthesised list.
func scenarioTestNames(header string) []string {
	h := strings.TrimSpace(header)
	if !strings.HasSuffix(h, ")") {
		return nil
	}
	open := strings.LastIndex(h, "(")
	if open < 0 {
		return nil
	}
	var names []string
	for part := range strings.SplitSeq(h[open+1:len(h)-1], ",") {
		names = append(names, strings.TrimSpace(part))
	}
	return names
}

// goTestFunctions returns the name of every top-level "func TestX(" in a _test.go file of the module, whatever its
// build tags.
func goTestFunctions(t *testing.T) map[string]bool {
	t.Helper()
	found := map[string]bool{}
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != repoRoot && (strings.HasPrefix(name, ".") || name == "plan") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			rest, ok := strings.CutPrefix(line, "func Test")
			if !ok {
				continue
			}
			end := strings.Index(rest, "(")
			if end < 0 {
				continue
			}
			found["Test"+rest[:end]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module: %v", err)
	}
	return found
}

// Pinned rule 10: a requirement header carries at most one id, so a header joining three ids becomes three
// requirements.
func TestSpecRequirementCarriesOneID(t *testing.T) {
	reqs, _ := readCapabilitySpecs(t)
	for _, r := range reqs {
		if len(r.ids) > 1 {
			t.Errorf("%s: requirement joins %d ids %v; split it into one requirement per id: %s",
				r.where, len(r.ids), r.ids, r.header)
		}
	}
}

// Pinned rule 10: the split keeps every requirement id, each in exactly one requirement header.
func TestSpecRequirementIDsSurviveTheSplit(t *testing.T) {
	reqs, _ := readCapabilitySpecs(t)
	where := map[string][]string{}
	for _, r := range reqs {
		for _, id := range r.ids {
			where[id] = append(where[id], r.where)
		}
	}
	for _, id := range specRequirementIDFloor {
		switch n := len(where[id]); {
		case n == 0:
			t.Errorf("requirement id %s no longer heads any requirement in openspec/specs", id)
		case n > 1:
			t.Errorf("requirement id %s heads %d requirements: %v", id, n, where[id])
		}
	}
}

// Pinned rule 10: a scenario states one case: exactly one WHEN line followed by exactly one THEN line (AND lines
// may follow the THEN), and neither packs a semicolon list of cases.
func TestSpecScenarioStatesOneCase(t *testing.T) {
	_, scens := readCapabilitySpecs(t)
	for _, s := range scens {
		if len(s.whens) != 1 || len(s.thens) != 1 {
			t.Errorf("%s: scenario has %d WHEN and %d THEN lines, want exactly one each: %s",
				s.where, len(s.whens), len(s.thens), s.header)
			continue
		}
		if len(s.order) < 2 || s.order[0] != "WHEN" || s.order[1] != "THEN" {
			t.Errorf("%s: scenario steps run %v, want WHEN, THEN, then any AND: %s", s.where, s.order, s.header)
		}
		if strings.Contains(s.whens[0], ";") {
			t.Errorf("%s: WHEN packs several cases in a semicolon list; give each case its own scenario: %s",
				s.where, s.whens[0])
		}
		if strings.Contains(s.thens[0], ";") {
			t.Errorf("%s: THEN packs several outcomes in a semicolon list; one case per scenario, extra outcomes "+
				"as AND lines: %s", s.where, s.thens[0])
		}
	}
}

// Pinned rule 10: every scenario header ends in "(TestA, TestB)" naming tests that exist in the module.
func TestSpecScenarioNamesExistingTests(t *testing.T) {
	_, scens := readCapabilitySpecs(t)
	funcs := goTestFunctions(t)
	for _, s := range scens {
		if len(s.tests) == 0 {
			t.Errorf("%s: scenario names no test in trailing parentheses: %s", s.where, s.header)
			continue
		}
		for _, name := range s.tests {
			if !strings.HasPrefix(name, "Test") || strings.ContainsAny(name, " \t") {
				t.Errorf("%s: %q in the trailing parentheses is not a test name: %s", s.where, name, s.header)
				continue
			}
			if !funcs[name] {
				t.Errorf("%s: scenario names %s, but no _test.go file declares func %s", s.where, name, name)
			}
		}
	}
}

// Pinned rule 10: the split keeps the spec-to-test mapping: every test a scenario named before is still named.
func TestSpecScenarioTestNamesSurviveTheSplit(t *testing.T) {
	_, scens := readCapabilitySpecs(t)
	named := map[string]bool{}
	for _, s := range scens {
		for _, name := range s.tests {
			named[name] = true
		}
	}
	for _, name := range specScenarioTestFloor {
		if !named[name] {
			t.Errorf("%s is no longer named by any scenario in openspec/specs", name)
		}
	}
}
