package terrakubeexec

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

const (
	testReceiptFirstFragment        = "first\r"
	testReceiptLegacyPrefixFragment = "CONFIGS_TERRAKUBE_"
	testReceiptOutcomeFragment      = "DEPLOYMENT_RESULT {\"outcome\":\"plan_failed\"}\n"
	testReceiptIncompleteFragment   = "TERRAKUBE_DEPLOYMENT_RESULT incomplete"
	testReceiptVersion              = 1
	testReceiptJobID                = "123"
	testReceiptWorkspaceID          = "00000000-0000-4000-8000-000000000001"
	testReceiptCommit               = "1111111111111111111111111111111111111111"
	testReceiptFailedOutcome        = "plan_failed"
	testReceiptPrefix               = "TERRAKUBE_DEPLOYMENT_RESULT "
	testReceiptExpectedJob          = "\"job_id\":\"123\""
	testReceiptLineFeed             = '\n'
	testReceiptCarriageReturn       = '\r'
)

func TestReceiptUsesItsOwnLineAfterFragmentedSubprocessOutput(t *testing.T) {
	var log bytes.Buffer
	output := &subprocessOutput{destination: &log}

	for _, fragment := range []string{
		testReceiptFirstFragment,
		testReceiptLegacyPrefixFragment,
		testReceiptOutcomeFragment,
		testReceiptIncompleteFragment,
	} {
		if _, err := fmt.Fprint(output, fragment); err != nil {
			t.Fatal(err)
		}
	}

	if err := output.finish(); err != nil {
		t.Fatal(err)
	}

	receipt := deploymentReceipt{
		Version:     testReceiptVersion,
		JobID:       testReceiptJobID,
		WorkspaceID: testReceiptWorkspaceID,
		CommitID:    testReceiptCommit,
		Outcome:     testReceiptFailedOutcome,
	}
	if err := receipt.write(&log); err != nil {
		t.Fatal(err)
	}

	var receipts int

	for _, line := range strings.FieldsFunc(
		log.String(),
		func(char rune) bool { return char == testReceiptLineFeed || char == testReceiptCarriageReturn },
	) {
		if strings.HasPrefix(line, testReceiptPrefix) {
			receipts++
		}
	}

	if receipts != 1 || !strings.Contains(log.String(), testReceiptExpectedJob) {
		t.Fatalf("expected one trusted, job-bound receipt: %q", log.String())
	}
}
