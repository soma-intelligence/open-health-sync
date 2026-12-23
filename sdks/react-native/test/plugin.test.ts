// SPDX-License-Identifier: AGPL-3.0-only

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { describe, it } from "node:test";

import {
  ANDROID_READ_PERMISSIONS,
  androidPermissions,
  applyAndroidManifest,
  applyEntitlements,
  applyGradleProperties,
  applyInfoPlist,
} from "../plugin/config.js";
import { HEALTH_DATA_TYPES, supportedTypes } from "../src/health/types.ts";

const P = "android.permission.health.";

function manifest() {
  return {
    manifest: {
      "uses-permission": [{ $: { "android:name": "android.permission.INTERNET" } }],
      application: [
        {
          activity: [
            {
              $: { "android:name": ".MainActivity" },
              "intent-filter": [{ action: [{ $: { "android:name": "android.intent.action.MAIN" } }] }],
            },
          ],
        },
      ],
    } as Record<string, any>,
  };
}

describe("Expo config plugin", () => {
  it("knows the read permission of every type Android has, and of no other", () => {
    assert.deepEqual(Object.keys(ANDROID_READ_PERMISSIONS).sort(), supportedTypes("android").sort());
  });

  it("gives each type the permission the Kotlin SDK table gives its record type", () => {
    // This file runs from dist-test/test, four levels under the repository root.
    const table = readFileSync(new URL("../../../../docs/sdks/kotlin.md", import.meta.url), "utf8");
    // | `STEPS` | `StepsRecord` | `READ_STEPS` | ...
    const rows = [...table.matchAll(/^\| `[A-Z0-9_]+` \| `(\w+)Record` \| `(READ_\w+)` \|/gm)];
    const kotlin = new Map(rows.map((m) => [m[1], m[2]]));
    assert.equal(kotlin.size, 40);
    for (const type of supportedTypes("android")) {
      const record = HEALTH_DATA_TYPES[type].android as string;
      assert.equal(ANDROID_READ_PERMISSIONS[type as keyof typeof ANDROID_READ_PERMISSIONS], kotlin.get(record), `${type} (${record})`);
    }
  });

  it("lets types share a permission and declares each permission once", () => {
    assert.equal(ANDROID_READ_PERMISSIONS.stepsCadence, ANDROID_READ_PERMISSIONS.steps);
    assert.equal(ANDROID_READ_PERMISSIONS.cyclingCadence, ANDROID_READ_PERMISSIONS.workouts);
    assert.equal(ANDROID_READ_PERMISSIONS.menstruationPeriod, ANDROID_READ_PERMISSIONS.menstrualFlow);
    // 40 types, 37 permissions, and the background read.
    assert.equal(androidPermissions().length, 38);
    assert.equal(new Set(androidPermissions()).size, 38);

    const m = manifest();
    applyAndroidManifest(m, { types: ["steps", "stepsCadence", "workouts", "cyclingCadence", "menstrualFlow", "menstruationPeriod"] });
    const names: string[] = m.manifest["uses-permission"].map((p: any) => p.$["android:name"]);
    assert.equal(new Set(names).size, names.length);
    assert.deepEqual(names, [
      "android.permission.INTERNET",
      `${P}READ_STEPS`,
      `${P}READ_EXERCISE`,
      `${P}READ_MENSTRUATION`,
      `${P}READ_HEALTH_DATA_IN_BACKGROUND`,
    ]);
  });

  it("lists the permissions of the chosen types", () => {
    assert.deepEqual(androidPermissions({ types: ["steps", "sleep", "heartRhythm", "steps"], history: true }), [
      `${P}READ_STEPS`,
      `${P}READ_SLEEP`,
      `${P}READ_HEALTH_DATA_IN_BACKGROUND`,
      `${P}READ_HEALTH_DATA_HISTORY`,
    ]);
    assert.deepEqual(androidPermissions({ types: ["weight"], backgroundRead: false }), [`${P}READ_WEIGHT`]);
    // Every type, and background reads, by default.
    assert.equal(androidPermissions().length, 38);
  });

  it("sets the HealthKit usage sentence and keeps one already there", () => {
    assert.equal(applyInfoPlist({}, { healthShareUsageDescription: "Why" }).NSHealthShareUsageDescription, "Why");
    assert.equal(applyInfoPlist({ NSHealthShareUsageDescription: "Mine" }).NSHealthShareUsageDescription, "Mine");
    assert.match(String(applyInfoPlist({}).NSHealthShareUsageDescription), /health data/);
  });

  it("adds the HealthKit entitlements", () => {
    assert.deepEqual(applyEntitlements({}), {
      "com.apple.developer.healthkit": true,
      "com.apple.developer.healthkit.background-delivery": true,
    });
    assert.deepEqual(applyEntitlements({}, { backgroundDelivery: false }), { "com.apple.developer.healthkit": true });
  });

  it("declares permissions, the rationale filter and the usage alias, once", () => {
    const m = manifest();
    applyAndroidManifest(m, { types: ["steps"] });
    applyAndroidManifest(m, { types: ["steps"] });

    assert.deepEqual(
      m.manifest["uses-permission"].map((p: any) => p.$["android:name"]),
      ["android.permission.INTERNET", `${P}READ_STEPS`, `${P}READ_HEALTH_DATA_IN_BACKGROUND`],
    );
    const app = m.manifest.application[0];
    const actions = app.activity[0]["intent-filter"].map((f: any) => f.action[0].$["android:name"]);
    assert.deepEqual(actions, ["android.intent.action.MAIN", "androidx.health.ACTION_SHOW_PERMISSIONS_RATIONALE"]);
    assert.equal(app["activity-alias"].length, 1);
    const alias = app["activity-alias"][0];
    assert.equal(alias.$["android:targetActivity"], ".MainActivity");
    assert.equal(alias.$["android:permission"], "android.permission.START_VIEW_PERMISSION_USAGE");
    assert.equal(alias["intent-filter"][0].category[0].$["android:name"], "android.intent.category.HEALTH_PERMISSIONS");
  });

  it("raises minSdk to 26 and leaves a higher one alone", () => {
    assert.deepEqual(applyGradleProperties([]), [{ type: "property", key: "android.minSdkVersion", value: "26" }]);
    assert.equal(applyGradleProperties([{ type: "property", key: "android.minSdkVersion", value: "24" }])[0]?.value, "26");
    assert.equal(applyGradleProperties([{ type: "property", key: "android.minSdkVersion", value: "29" }])[0]?.value, "29");
  });
});
