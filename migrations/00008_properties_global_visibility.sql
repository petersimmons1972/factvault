-- +goose Up
-- +goose StatementBegin

-- Root cause (#267): the generic tenant_isolation policy applied to every table
-- in 00001_initial_schema.sql (`tenant_id = current_setting('app.tenant_id')`)
-- was also applied to `properties`. But `properties.tenant_id` is intentionally
-- nullable — NULL means a shared/global property visible to every tenant (see
-- the `uq_properties_tenant_slug` UNIQUE NULLS NOT DISTINCT constraint, and the
-- explicit `tenant_id = $2 OR tenant_id IS NULL` lookup already used in
-- internal/workers/extract.go). Because `properties` is FORCE ROW LEVEL
-- SECURITY, the generic policy silently hid every global (tenant_id IS NULL)
-- property row from all app_user-scoped queries, including the
-- `statements JOIN properties` in internal/assembler/bundle.go. Any statement
-- whose property was global (or any tenant-scoped query joining through such a
-- property) was dropped entirely from the assembled bundle, which is why
-- POST /briefs/generate produced key_claims=null even though the underlying
-- statement rows existed with confidence above the extraction threshold.
--
-- Fix: SELECT/USING allows both the caller's own tenant rows and global rows.
-- WITH CHECK is left restricted to the caller's own tenant so that app_user
-- (tenant-scoped requests) cannot itself create/mutate global properties;
-- global properties are only ever inserted with an explicit real tenant_id by
-- application code (extract.go, examples/loader.go), so this does not change
-- existing write behavior.
--
-- Addendum (issue #269 gap): a single ALL-command policy with one USING and
-- one WITH CHECK clause does NOT protect DELETE the way it protects
-- INSERT/UPDATE. WITH CHECK is only evaluated for INSERT and for the *new*
-- row of an UPDATE — it plays no role in DELETE. DELETE is governed solely by
-- USING, and this policy's USING clause admits global rows (tenant_id IS
-- NULL) so that SELECT can see them. Verified live against Postgres: under
-- the single-policy version, `DELETE FROM properties WHERE id = <global>` as
-- app_user with a tenant GUC set SUCCEEDED (`DELETE 1`), silently destroying
-- a shared/global property — violating issue #269's acceptance criterion
-- that app_user cannot insert/update/delete global properties.
--
-- Fixed by splitting into command-specific policies (Postgres does not allow
-- one CREATE POLICY to target more than one of INSERT/UPDATE/DELETE, so this
-- requires four policies rather than one):
--   SELECT: tenant match OR global (unchanged read behavior).
--   INSERT/UPDATE/DELETE: tenant match only. Global rows are therefore
--   completely immutable to app_user for every write command, not just
--   INSERT/UPDATE.
DROP POLICY IF EXISTS tenant_isolation ON properties;

CREATE POLICY properties_select_tenant_or_global ON properties
FOR SELECT
USING (
    tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid
    OR tenant_id IS NULL
);

CREATE POLICY properties_insert_tenant_only ON properties
FOR INSERT
WITH CHECK (
    tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid
);

CREATE POLICY properties_update_tenant_only ON properties
FOR UPDATE
USING (
    tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid
)
WITH CHECK (
    tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid
);

CREATE POLICY properties_delete_tenant_only ON properties
FOR DELETE
USING (
    tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP POLICY IF EXISTS properties_delete_tenant_only ON properties;
DROP POLICY IF EXISTS properties_update_tenant_only ON properties;
DROP POLICY IF EXISTS properties_insert_tenant_only ON properties;
DROP POLICY IF EXISTS properties_select_tenant_or_global ON properties;

CREATE POLICY tenant_isolation ON properties
USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
-- +goose StatementEnd
