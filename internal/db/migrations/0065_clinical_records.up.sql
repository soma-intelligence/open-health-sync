-- SPDX-License-Identifier: AGPL-3.0-only
--
-- Clinical records: the chart of a user as a health system returned it, one row per FHIR R4
-- resource (Condition, AllergyIntolerance, MedicationRequest, Immunization, Procedure,
-- DiagnosticReport). See docs/specs/health-records.md.
--
-- external_id is the resource's own reference, '<type>/<id>', the key an update and a deletion
-- find the row by. captured_at is when the raw object the row came from was captured: the latest
-- copy of a resource wins. category is the consent category the resource is filed under
-- (internal/consent): 'labs' for the report of laboratory results, else 'clinical'. Under the
-- vault resource is NULL and the resource is in sealed (docs/specs/vault.md): its codes, names,
-- dates and notes are never in clear.
CREATE TABLE ohs_data.clinical_records (
    id            bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id     uuid        NOT NULL,
    user_id       uuid        NOT NULL,
    provider      text        NOT NULL,
    resource_type text        NOT NULL,
    external_id   text        NOT NULL,
    category      text        NOT NULL DEFAULT 'clinical',
    resource      jsonb,
    sealed        bytea,
    content_mac   bytea,
    captured_at   timestamptz,
    ingested_at   timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT clinical_records_key UNIQUE (tenant_id, user_id, provider, external_id),
    CONSTRAINT clinical_records_external_check CHECK (starts_with(external_id, resource_type || '/')),
    CONSTRAINT clinical_records_resource_check CHECK (resource IS NOT NULL OR sealed IS NOT NULL)
);
CREATE INDEX clinical_records_user_type ON ohs_data.clinical_records (tenant_id, user_id, resource_type, id);
