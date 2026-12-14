#!/usr/bin/env bash
#
# Runs the security regressions by name, and fails when a name matches no test.
#
# `go test -run` with no match in a package prints "no tests to run" and exits 0, so renaming a
# guard would drop it from this gate without failing anything.
set -uo pipefail

cd "$(dirname "$0")/.." || exit 1

packages=(./internal/serve ./internal/customql ./internal/store ./cmd/codeql-abom ./internal/execution ./internal/harness
	./internal/authz ./internal/access ./internal/egress ./internal/loopback ./internal/authoringpool ./internal/agentnet ./internal/telemetry
	./internal/ghapp)
prefixes=(
	TestHTTPBoundary
	TestQueryLifecycle
	TestDeployedSuite
	TestEveryAPIMutation
	TestARequestTheBoundary
	TestAControlWhose
	TestOnlyTheDecisionPointWrites
	TestEveryCommand
	TestEveryDecidingCommand
	TestEveryEntryPoint
	TestAnEventNamesAPrintedTreeOnlyByItsDigest
	TestTheGuideLinksAPrintedTreeOnlyByADigest
	TestOnlyASessionsAgentHoldsItsCopilotToken
	TestASealedSessionsAgentWritesNothingTheWorkerReads
	TestAReportThatIsNotTheNextOfThisAttemptsChainIsRefused
	TestWhatASessionLeftIsReadOnlyAsItLeftIt
	TestASessionsPackIsPreparedWhereTheAgentCannotWrite
	TestASessionsTestsRunOnACopyOfThePackTheAgentCannotWrite
	TestASessionsTestsRefuseALinkOrAPipeInThePack
	TestWhatASessionsTestsLeftGoesBackThroughNoLink
	TestTheHarnessReadsOnlyRegularFiles
	TestACommandsEvidenceCarriesNoCredential
	TestTheSignedBytesAreDSSEsPreAuthenticationEncoding
	TestAnEnvelopeOpensOnlyAsSignedByAKeyTrustedAtTheTime
	TestAVerifierFindsTheFirstAlteredReorderedOrMissingEntry
	TestEveryRegisteredOperationNeedsARankedRole
	TestAnOperationPermitsItsRoleAndThoseAboveIt
	TestEachPrincipalIsHeldToAnAllowanceOfDecisions
	TestARetiredKey
	TestARowRewrittenWhereARetiredKeyWasTrusted
	TestOnlyACheckpointByAKeyStillDecidingVouches
	TestAKeyRotatedAwaySignsNothingMore
	TestEachKMSKeyRetiresTheOthers
	TestNoKeyIsMadeBesideALogAnotherKeySigned
	TestNoLocalKeyIsMadeWhileAKMSKeyDecides
	TestACallbackThatIsNotThisLoginsAnswerSignsNobodyIn
	TestAProvidersRefusalIsLoggedWithoutWritingLinesOfItsOwn
	TestASignInCompletesHoweverManyAreStartedAfterIt
	TestTheReturnAfterSigningInStaysOnThisSite
	TestASessionEndsAndCannotBeInvented
	TestASignOutDuringARefreshOfTheSessionStaysSignedOut
	TestASignOutWhileASessionIsReadBackStaysSignedOut
	TestASessionSignedOutElsewhereEndsAtItsNextRefresh
	TestARequestThatReadTheSessionEarlierNeverBringsBackOneEndedForItsRole
	TestAnOlderReadOfARoleNeverReplacesANewerOne
	TestTheNewestChangeToASessionIsTheOneKept
	TestARoleIsReadAgainForTheAccountNotTheLogin
	TestARemovedMemberIsSignedOutByTheirFirstRequestAfterTheRefreshWindow
	TestAMembershipThatCannotBeReadIsNoRoleForThatRequest
	TestAMembershipChangeGitHubReportsHasEveryRoleReadBeforeItReadAgain
	TestAReadWhileTheRoleIsReadAgainWaitsForWhatItFinds
	TestARoleRefreshThatNeverComesIsRefused
	TestAMembershipChangeIsReadAgainWhateverTheRefreshSetting
	TestAMembershipChangeReportedDuringSignInHasTheRoleReadAgain
	TestAGrantNamesATeamOfTheHomeOrgOrItsOwners
	TestSomeoneNoGrantNamesIsNotSignedIn
	TestASessionEndsOnceNobodyHasUsedItForTheIdleLimit
	TestTheSessionCookieEndsWithTheBrowser
	TestATokenThatNeverExpiresSignsNobodyIn
	TestASignInRefusalNamesThePageThatSaysWhy
	TestOnlyAPersonOpeningAPageWithNoSessionGoesStraightToSignIn
	TestTheLogNeverKeepsASignInsCode
	TestTheHomeAppKeepsTheClientSecretItSignsPeopleInWith
	TestAClientSecretOthersCanReadIsRefused
	TestAppStatusNamesTheKeyByFingerprintAndPrintsNoSecret
	TestServeReadsEveryChannelItsAppsDeliverTo
	TestARoleMapThatCannotBeReadIsRefused
	TestOnlyThisMachineIsLoopback
	TestEgressTunnelsOnlyToAllowedHosts
	TestEgressRefusesEverythingButATunnel
	TestEgressMatchesHostsExactly
	TestEgressForwardsOnlyCopilotPathsOnAnInspectedHost
	TestTheAuthorityIsConstrainedToTheInspectedHosts
	TestAnAuthoritySignsForNoIPAddress
	TestAnAuthoritySignsForNoSubdomainOfItsHost
	TestTheProxyReachesAnAllowedNameOnlyAtPublicAddresses
	TestOnlyAnAddressOnThePublicInternetIsPublic
	TestTheProxyAnswersOnlyTheClientsItAdmits
	TestTheProxyHoldsNoMoreTunnelsThanItsBound
	TestAnInspectedConnectionCountsAgainstTheTunnelBound
	TestAPrivateDestinationIs
	TestAWaitingSessionIsCheckedAgainAsItBegins
	TestASessionWhoseTestsLeftSomethingElsewhereLandsNothing
	TestNoHeaderOrQueryEverReachesTheLog
	TestNoAuthoritysKeyLeavesTheListener
	TestAnAuthorityReachesASessionsPodAsItsCertificatesAlone
	TestOnlyASessionsAgentTrustsItsListenersAuthorities
	TestASessionsAgentMountsNoIdentity
	TestASessionsPodHasNoDNS
	TestTheAuthoringPoolsNetworkPolicyGivesItNoDNS
	TestASessionsPodReachesOutOnlyThroughTheListenerItIsPinnedTo
	TestASessionIsLaunchedOnlyPinned
	TestAListenersAuthoritiesAreTrustedOnlyAsItsOwnIdentitySignedThem
	TestAWatchTheCoordinatorMayNotOpenRefusesSessionsWhileItRetries
	TestAPublicationReadBeforeAListenerWentUnreadyIsDiscarded
	TestADeniedRequestCannotBreakTheEgressLog
	TestAReadinessCheckKeepsTheRefusalItRead
	TestNoSessionIsPinnedToAVerifiedListenerOnceTheWatchIsForbidden
	TestASessionPinnedBeforeAListenerWhoseClockIsAhead
	TestOnlyKindOpensGrafanaToAnonymousViewersOrPrometheusAdminAPI
)

pattern="^($(IFS='|'; echo "${prefixes[*]}"))"
out=$(mktemp)
trap 'rm -f "$out"' EXIT

go test "${packages[@]}" -run "$pattern" -count=1 -v >"$out" 2>&1
status=$?
if [ $status -ne 0 ]; then
	grep -E '^(--- FAIL|FAIL|panic:|\s+\S+_test\.go:[0-9]+:)' "$out"
	echo "security-test: failed"
	exit $status
fi

missing=0
for prefix in "${prefixes[@]}"; do
	if ! grep -qE "^--- PASS: ${prefix}" "$out"; then
		echo "security-test: no test named ${prefix}* ran; a guard was renamed or removed"
		missing=1
	fi
done
[ $missing -eq 0 ] || exit 1
echo "security-test: $(grep -cE '^--- PASS: ' "$out") guards passed"
