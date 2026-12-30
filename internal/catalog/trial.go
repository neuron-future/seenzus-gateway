package catalog

import (
	"context"
	"io"
	"net/http"
	"os"

	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const xiaomiCommit = "75b3acb6325a3a8d295688b13904737d6738a6a5"
const xiaomiArchive = "8e66cba110aaf729fd58d6aace8d72deda7bd0022da56766f148bb929bf01059"
const xiaomiLicense = "a215c70236368e05dd1a6a85aff7a880065c64b041efd1f54366ac9f070b95e4"
const TrialNotice = "仅限本人非商业内部试用。请先审阅原始许可，商业及云接口授权尚未确认。 Personal noncommercial internal trial only. Review the original license. Commercial and cloud API rights are not confirmed."

const xiaomiRepository = "https://github.com/XiaoMi/ha_xiaomi_home"
const xiaomiLicenseURL = xiaomiRepository + "/blob/" + xiaomiCommit + "/LICENSE.md"
const xiaomiRawLicense = "https://raw.githubusercontent.com/XiaoMi/ha_xiaomi_home/" + xiaomiCommit + "/LICENSE.md"

func xiaomiNotice() string {
	if availability.TrialRequested() {
		return TrialNotice
	}
	return NoncommercialNotice
}

func (c *Catalog) previewXiaomi(ctx context.Context) (Plan, error) {
	res, err := c.get(ctx, xiaomiRawLicense)
	if err != nil {
		return Plan{}, config.NewError(4, "license_failed", "Unable to retrieve the pinned Xiaomi Home license.")
	}
	defer res.Body.Close()
	text, err := io.ReadAll(io.LimitReader(res.Body, maxLicense+1))
	if res.StatusCode != http.StatusOK || err != nil || len(text) > maxLicense || !validLicenseText(text) || hashBytes(text) != xiaomiLicense {
		return Plan{}, config.NewError(4, "license_failed", "Cannot verify the pinned Xiaomi Home license.")
	}
	return Plan{Integration: xiaomiEntry(), DryRun: true, Commit: xiaomiCommit,
		LicenseURL: xiaomiLicenseURL, LicenseText: string(text), LicenseSHA256: xiaomiLicense,
		Notice: xiaomiNotice(), DownloadSource: "github", Integrity: "catalog", ConfigFlow: true}, nil
}

func xiaomiEntry() Integration {
	return Integration{Domain: availability.XiaomiHome, Name: "Xiaomi Home", Source: "community", Repository: xiaomiRepository, Version: xiaomiCommit, ArchiveSHA256: xiaomiArchive, License: "Upstream Xiaomi license", Noncommercial: true}
}

func checkXiaomiPlan(p Plan) error {
	if p.DownloadSource != "github" || p.Domain != availability.XiaomiHome || p.Repository != xiaomiRepository ||
		p.Version != xiaomiCommit || p.Commit != xiaomiCommit || p.ArchiveSHA256 != xiaomiArchive || p.Integrity != "catalog" ||
		p.LicenseURL != xiaomiLicenseURL || p.LicenseSHA256 != xiaomiLicense || !p.Noncommercial || p.Notice != xiaomiNotice() || !p.ConfigFlow {
		return changedTree
	}
	return nil
}

// VerifyXiaomiHome checks the live installation against the control-plane receipt,
// even when a manifest already exists and authorization skips installation.
func VerifyXiaomiHome(ctx context.Context, root string) error {
	dir, p, err := localInstall(root, availability.XiaomiHome)
	if dir != nil {
		defer dir.Close()
	}
	if err != nil || dir == nil || p != nil {
		return changedTree
	}
	record, err := readRecord(dir, availability.XiaomiHome)
	if err != nil || checkXiaomiPlan(record) != nil {
		return changedTree
	}
	return New(root).verifyXiaomiTree(ctx, dir, record)
}

func (c *Catalog) verifyXiaomiTree(ctx context.Context, dir *os.Root, p Plan) error {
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
