package catalog

import (
	"context"
	"os"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
)

const trialCommit = "75b3acb6325a3a8d295688b13904737d6738a6a5"
const trialArchive = "8e66cba110aaf729fd58d6aace8d72deda7bd0022da56766f148bb929bf01059"
const trialLicense = "a215c70236368e05dd1a6a85aff7a880065c64b041efd1f54366ac9f070b95e4"
const TrialNotice = "仅限本人非商业内部试用。请先审阅原始许可，商业及云接口授权尚未确认。 Personal noncommercial internal trial only. Review the original license. Commercial and cloud API rights are not confirmed."

func trialEntry() Integration {
	return Integration{Domain: availability.TrialDomain, Name: "Xiaomi Home", Source: "community", Repository: "https://github.com/XiaoMi/ha_xiaomi_home", Version: trialCommit, ArchiveSHA256: trialArchive, License: "Upstream Xiaomi license", Noncommercial: true}
}

func checkTrialPlan(p Plan) error {
	if p.DownloadSource != "github" || p.Domain != availability.TrialDomain || p.Repository != trialEntry().Repository || p.Version != trialCommit || p.Commit != trialCommit || p.ArchiveSHA256 != trialArchive || p.Integrity != "catalog" || p.LicenseSHA256 != trialLicense || !p.Noncommercial || p.Notice != TrialNotice || !p.ConfigFlow {
		return changedTree
	}
	return nil
}

// VerifyTrial checks the live installation against the control-plane receipt,
// even when a manifest already exists and authorization skips installation.
func VerifyTrial(ctx context.Context, root string) error {
	dir, p, err := localInstall(root, availability.TrialDomain)
	if dir != nil {
		defer dir.Close()
	}
	if err != nil || dir == nil || p != nil {
		return changedTree
	}
	record, err := readRecord(dir, availability.TrialDomain)
	if err != nil || checkTrialPlan(record) != nil {
		return changedTree
	}
	return New(root).verifyTrialTree(ctx, dir, record)
}

func (c *Catalog) verifyTrialTree(ctx context.Context, dir *os.Root, p Plan) error {
	private, err := c.approvalDir()
	if err != nil {
		return changedTree
	}
	defer private.Close()
	a, err := readReceipt(private, p.Domain)
	if err != nil {
		return changedTree
	}
	return a.verifyActive(ctx, dir, p.recordSHA)
}
