// SPDX-License-Identifier: AGPL-3.0-only

import 'package:flutter_test/flutter_test.dart';
import 'package:open_health_sync_health/open_health_sync_health.dart';

/// The record types of the Kotlin SDK's `HealthConnectRecordType`, in its
/// order. A type added there must be named here too.
const _healthConnectRecordTypes = [
  'Steps',
  'HeartRate',
  'RestingHeartRate',
  'HeartRateVariabilityRmssd',
  'OxygenSaturation',
  'RespiratoryRate',
  'BodyTemperature',
  'BloodPressure',
  'BloodGlucose',
  'Weight',
  'Height',
  'BodyFat',
  'ActiveCaloriesBurned',
  'TotalCaloriesBurned',
  'BasalMetabolicRate',
  'Distance',
  'SleepSession',
  'ExerciseSession',
  'MenstruationFlow',
  'IntermenstrualBleeding',
  'Nutrition',
  'Hydration',
  'Vo2Max',
  'LeanBodyMass',
  'BoneMass',
  'BodyWaterMass',
  'BasalBodyTemperature',
  'FloorsClimbed',
  'WheelchairPushes',
  'ElevationGained',
  'StepsCadence',
  'CyclingPedalingCadence',
  'Power',
  'Speed',
  'SkinTemperature',
  'MindfulnessSession',
  'MenstruationPeriod',
  'SexualActivity',
  'OvulationTest',
  'CervicalMucus',
];

void main() {
  test('every type is on at least one platform', () {
    for (final type in HealthDataType.values) {
      expect(
        type.healthKit.isNotEmpty || type.healthConnect.isNotEmpty,
        isTrue,
        reason: type.name,
      );
    }
  });

  test('every Health Connect record type is named exactly once', () {
    final named = [
      for (final type in HealthDataType.values) ...type.healthConnect,
    ];
    expect(named.toSet(), _healthConnectRecordTypes.toSet());
    expect(named, hasLength(_healthConnectRecordTypes.length));
  });

  test('HealthKit entries are identifiers or one of the three groups', () {
    const groups = {'@quantities', '@nutrition', '@categories'};
    for (final type in HealthDataType.values) {
      for (final id in type.healthKit) {
        expect(id.startsWith('HK') || groups.contains(id), isTrue, reason: id);
      }
    }
  });

  test('the new names stand for the same types as in React Native', () {
    const healthConnect = {
      HealthDataType.vo2Max: 'Vo2Max',
      HealthDataType.flightsClimbed: 'FloorsClimbed',
      HealthDataType.leanBodyMass: 'LeanBodyMass',
      HealthDataType.basalBodyTemperature: 'BasalBodyTemperature',
      HealthDataType.mindfulSession: 'MindfulnessSession',
      HealthDataType.boneMass: 'BoneMass',
      HealthDataType.bodyWaterMass: 'BodyWaterMass',
      HealthDataType.wheelchairPushes: 'WheelchairPushes',
      HealthDataType.elevationGained: 'ElevationGained',
      HealthDataType.stepsCadence: 'StepsCadence',
      HealthDataType.cyclingCadence: 'CyclingPedalingCadence',
      HealthDataType.exercisePower: 'Power',
      HealthDataType.exerciseSpeed: 'Speed',
      HealthDataType.skinTemperature: 'SkinTemperature',
      HealthDataType.menstruationPeriod: 'MenstruationPeriod',
      HealthDataType.sexualActivity: 'SexualActivity',
      HealthDataType.ovulationTest: 'OvulationTest',
      HealthDataType.cervicalMucus: 'CervicalMucus',
    };
    healthConnect.forEach((type, name) {
      expect(type.healthConnect, [name], reason: type.name);
    });

    const healthKit = {
      HealthDataType.vo2Max: 'HKQuantityTypeIdentifierVO2Max',
      HealthDataType.flightsClimbed: 'HKQuantityTypeIdentifierFlightsClimbed',
      HealthDataType.leanBodyMass: 'HKQuantityTypeIdentifierLeanBodyMass',
      HealthDataType.basalBodyTemperature:
          'HKQuantityTypeIdentifierBasalBodyTemperature',
      HealthDataType.mindfulSession: 'HKCategoryTypeIdentifierMindfulSession',
      HealthDataType.wheelchairPushes: 'HKQuantityTypeIdentifierPushCount',
      HealthDataType.cyclingCadence: 'HKQuantityTypeIdentifierCyclingCadence',
      HealthDataType.sexualActivity: 'HKCategoryTypeIdentifierSexualActivity',
      HealthDataType.ovulationTest:
          'HKCategoryTypeIdentifierOvulationTestResult',
      HealthDataType.cervicalMucus:
          'HKCategoryTypeIdentifierCervicalMucusQuality',
    };
    healthKit.forEach((type, id) {
      expect(type.healthKit, [id], reason: type.name);
    });

    // Android only: HealthKit has no type for these.
    for (final type in [
      HealthDataType.boneMass,
      HealthDataType.bodyWaterMass,
      HealthDataType.elevationGained,
      HealthDataType.stepsCadence,
      HealthDataType.exercisePower,
      HealthDataType.exerciseSpeed,
      HealthDataType.skinTemperature,
      HealthDataType.menstruationPeriod,
    ]) {
      expect(type.healthKit, isEmpty, reason: type.name);
    }
  });

  test('the support map answers per platform', () {
    const ecg = HealthDataType.electrocardiogram;
    expect(ecg.isSupportedOn(HealthPlatform.healthKit), isTrue);
    expect(ecg.isSupportedOn(HealthPlatform.healthConnect), isFalse);
    expect(
      HealthDataType.totalEnergy.isSupportedOn(HealthPlatform.healthKit),
      isFalse,
    );
    expect(
      HealthDataType.supportedOn(HealthPlatform.healthConnect),
      isNot(contains(ecg)),
    );
    expect(
      HealthDataType.supportedOn(HealthPlatform.healthKit),
      contains(HealthDataType.steps),
    );
  });

  test('a native type gives back its Dart type', () {
    expect(
      HealthDataType.fromNative(HealthPlatform.healthConnect, 'SleepSession'),
      {HealthDataType.sleep},
    );
    expect(
      HealthDataType.fromNative(
        HealthPlatform.healthKit,
        'HKQuantityTypeIdentifierBloodPressureSystolic',
      ),
      {HealthDataType.bloodPressure},
    );
    // A dietary type is a member of the nutrition group.
    expect(
      HealthDataType.fromNative(
        HealthPlatform.healthKit,
        'HKQuantityTypeIdentifierDietaryProtein',
      ),
      {HealthDataType.nutrition},
    );
    expect(
      HealthDataType.fromNative(
        HealthPlatform.healthKit,
        'HKQuantityTypeIdentifierDietaryWater',
      ),
      {HealthDataType.nutrition, HealthDataType.hydration},
    );
    expect(
      HealthDataType.fromNative(HealthPlatform.healthConnect, 'Unknown'),
      isEmpty,
    );
  });
}
