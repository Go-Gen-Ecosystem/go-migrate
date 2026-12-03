# SPDX-License-Identifier: Apache-2.0
# The QL scenarios open file databases in Go's per-test temporary directories.
start_fixture() { :; }

check_fixture() {
  check_package ./ql TestDiskConcurrentApprovedApply TestDiskExecuteMarkerCollisionRollsBack \
    TestDiskCrashRecoveryReopenAndRollback TestDiskApprovalRejectsOtherFileAndReplacementTable \
    TestDiskCrashRecoveryReopenAndRollback/before_commit TestDiskCrashRecoveryReopenAndRollback/after_commit \
    TestDiskJournalDetectsMissingReceiptBeforeRollback TestDiskMigrateExistingFormatOne \
    TestQLFormatTwoRejectedWithoutChangingDatabaseOrWAL
  check_package ./internal/cli TestQLNativeCLIAndMCPDefaultWorkflow
}
