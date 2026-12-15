import assert from "node:assert/strict";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { createHash } from "node:crypto";
import path from "node:path";
import { widthOK } from "./browser.mjs";

// Four native Chromium combinations, always using actual rendered page content.
export async function captureAuthMatrix(page, out, name) {
  await mkdir(out, { recursive: true });
  const initialViewport = page.viewportSize();
  const initialScheme = await page.evaluate(() =>
    matchMedia("(prefers-color-scheme:dark)").matches ? "dark" : "light",
  );
  const initialAppearance = await page.evaluate(
    () => document.documentElement.dataset.theme || null,
  );
  async function apply(scheme) {
    await page.emulateMedia({ colorScheme: scheme });
    // The OS preference change may asynchronously rename the theme button.
    // Use a stable button locator, and only click for an explicit conflicting override.
    const override = await page.evaluate(
      () => document.documentElement.dataset.theme,
    );
    if (override && override !== scheme) {
      await page.getByRole("button", { name: /切换(深|浅)色外观/ }).click();
    }
    await page.waitForFunction(
      (expected) =>
        (document.documentElement.dataset.theme ||
          (matchMedia("(prefers-color-scheme:dark)").matches
            ? "dark"
            : "light")) === expected,
      scheme,
    );
  }
  try {
    for (const [viewport, size] of [
      ["desktop", { width: 1280, height: 850 }],
      ["mobile", { width: 390, height: 844 }],
    ]) {
      await page.setViewportSize(size);
      for (const scheme of ["light", "dark"]) {
        await apply(scheme);
        assert.equal(await widthOK(page), size.width);
        await page.screenshot({
          path: path.join(out, name + "-" + viewport + "-" + scheme + ".png"),
        });
      }
    }
  } finally {
    if (initialViewport) await page.setViewportSize(initialViewport);
    await apply(initialAppearance || initialScheme);
    await page.emulateMedia({ colorScheme: initialScheme });
  }
}

export async function saveAuthEvidence(out, scenes, report) {
  const screenshots = {};
  for (const name of scenes) {
    for (const width of ["desktop", "mobile"]) {
      for (const theme of ["light", "dark"]) {
        const file = [name, width, theme].join("-") + ".png";
        screenshots[file] = createHash("sha256")
          .update(await readFile(path.join(out, file)))
          .digest("hex");
      }
    }
  }
  await writeFile(
    path.join(out, "report.json"),
    JSON.stringify(
      {
        ...report,
        viewports: { desktop: [1280, 850], mobile: [390, 844] },
        schemes: ["light", "dark"],
        screenshots,
      },
      null,
      2,
    ),
  );
}
