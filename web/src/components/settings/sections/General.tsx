import { hydrateConfig } from '../../../config'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { api, fmt, type RetentionSettingKey, type RetentionSettingState, type RetentionState } from '../../../api'
import {
  daysHeld,
  flowRetentionWarning,
  projectedBytes,
  validRetentionDays,
} from '../../../lib/retention'
import { useAppConfirm } from '../../ui/appConfirm'
import { SectionHeader } from '../Shell'
import { Btn, Field, LoadError, SaveErrorBanner, Section, StyleScope, Tag } from '../shared'

// General: small set of curated app-wide settings stored in
// app_settings (KV). The closed key set lives on the api side
// (validGeneralKey); this UI maps them to typed inputs.

type Form = {
  default_time_range: '5m' | '15m' | '1h' | '6h' | '24h'
  default_theme: 'system' | 'dark' | 'light'
  timezone: string
  flow_retention_days: number
  counter_retention_days: number
  log_retention_days: number
  new_devices: 'auto' | 'approval'
  temperature_unit: 'F' | 'C'
}

// The retention defaults are the api's (store.RetentionTargets): what
// is in force while nothing is stored.
const DEFAULTS: Form = {
  default_time_range: '5m',
  default_theme: 'system',
  timezone: 'UTC',
  flow_retention_days: 7,
  counter_retention_days: 30,
  log_retention_days: 14,
  new_devices: 'auto',
  temperature_unit: 'F',
}

// timeZoneOptions lists UTC, then every zone the browser knows. The
// saved value is kept in the list even if this browser does not know
// it, so opening the form never changes it silently.
function timeZoneOptions(current: string): string[] {
  const known =
    typeof Intl.supportedValuesOf === 'function' ? Intl.supportedValuesOf('timeZone') : []
  const all = ['UTC', ...known.filter((tz) => tz !== 'UTC')]
  return current && !all.includes(current) ? [current, ...all] : all
}

const RETENTION_KEYS: RetentionSettingKey[] = [
  'flow_retention_days',
  'counter_retention_days',
  'log_retention_days',
]

const RETENTION_LABEL: Record<RetentionSettingKey, string> = {
  flow_retention_days: 'flow retention',
  counter_retention_days: 'counter retention',
  log_retention_days: 'device log retention',
}

function isRetentionKey(k: string): k is RetentionSettingKey {
  return (RETENTION_KEYS as string[]).includes(k)
}

export function General() {
  const list = useQuery({
    queryKey: ['app-settings'],
    queryFn: () => api.listGeneralSettings(),
  })

  const [form, setForm] = useState<Form>(DEFAULTS)
  // Keys the operator has edited but not yet saved. Server data never
  // overwrites these — only clean fields track the server.
  const [dirty, setDirty] = useState<Set<keyof Form>>(new Set())

  // Hydrate from the server on first load and after every refetch
  // (e.g. post-save, or the global refresh button), but keep any
  // in-progress edits: dirty fields retain their local value.
  useEffect(() => {
    if (!list.data) return
    const byName: Record<string, unknown> = {}
    for (const r of list.data.rows) byName[r.name] = r.value
    const server = { ...DEFAULTS, ...(byName as Partial<Form>) } as Form
    setForm((prev) => {
      const keep: Partial<Form> = {}
      for (const k of dirty) Object.assign(keep, { [k]: prev[k] })
      return { ...server, ...keep }
    })
  }, [list.dataUpdatedAt])

  // What each retention setting is and what its tables hold now. Polled
  // while a table's TTL rewrite runs, so "applying…" clears by itself.
  const retention = useQuery({
    queryKey: ['retention-state'],
    queryFn: () => api.getRetentionState(),
    refetchInterval: (q) =>
      q.state.data?.settings.some((s) => s.tables.some((t) => t.applying)) ? 5000 : false,
  })
  const confirm = useAppConfirm()

  const qc = useQueryClient()
  const save = useMutation({
    // Only PUT keys the operator actually changed. Avoids rewriting
    // every key (and audit-logging it) on every save. A retention key
    // is applied to its tables' TTL by the api before it answers.
    mutationFn: async (changes: Partial<Form>) => {
      for (const [key, value] of Object.entries(changes)) {
        if (isRetentionKey(key)) await api.putRetentionSetting(key, value as number)
        else await api.putGeneralSetting(key, value)
      }
    },
    // Re-read the effective config so a new timezone, default or
    // "new devices" mode shows on the next render without a page
    // reload, then refetch everything that depends on them.
    onSuccess: async () => {
      await hydrateConfig()
      return qc.invalidateQueries()
    },
    // Failed save: mark the attempted keys dirty again so the next
    // refetch doesn't overwrite them and the operator can retry. A
    // retention setting can be saved with a table's TTL not set (the
    // api answers 500 naming it): re-read the live state so the table
    // shows as not applied, and saving again retries.
    onError: (_err, changes) => {
      setDirty((prev) => new Set([...prev, ...(Object.keys(changes) as (keyof Form)[])]))
      return qc.invalidateQueries({ queryKey: ['retention-state'] })
    },
  })
  const invalidRetention = RETENTION_KEYS.filter((k) => dirty.has(k) && !validRetentionDays(form[k]))
  const submit = async () => {
    const changes: Partial<Form> = {}
    for (const k of dirty) Object.assign(changes, { [k]: form[k] })
    // Lowering a retention deletes the data past it: say what goes,
    // and save nothing unless the operator goes ahead.
    const lowered = RETENTION_KEYS.flatMap((k) => {
      const live = retention.data?.settings.find((s) => s.setting === k)
      const next = changes[k]
      return live && next !== undefined && next < live.days ? [{ key: k, live, next }] : []
    })
    if (lowered.length > 0) {
      const ok = await confirm({
        title: 'Lower retention?',
        tone: 'crit',
        confirmLabel: 'Lower and delete',
        body: (
          <div data-testid="retention-lower-confirm">
            {lowered.map(({ key, live, next }) => (
              <p key={key} className="mb-2">
                <strong>{RETENTION_LABEL[key]}</strong> {live.days} → {next} days: data older than {next}{' '}
                days is deleted from {live.tables.map((t) => t.table).join(' and ')}. It cannot be
                recovered.
              </p>
            ))}
            <p className="text-dim">The deletion runs in the background after saving.</p>
          </div>
        ),
      })
      if (!ok) return
    }
    // Clear dirty up front so the post-save refetch can hydrate the
    // saved keys; anything edited while the save is in flight is
    // re-marked dirty by set() and survives that refetch.
    setDirty(new Set())
    save.mutate(changes)
  }

  const set = <K extends keyof Form>(k: K, v: Form[K]) => {
    setForm({ ...form, [k]: v })
    setDirty(new Set([...dirty, k]))
  }

  return (
    <div>
      <SectionHeader
        eyebrow="General"
        title="Display & defaults"
        subtitle="App-wide defaults that travel with new sessions and operator-visible chrome."
      />
      <StyleScope />

      {/* Without this, a failed load leaves the form showing built-in
          defaults as if they were the saved values. */}
      {list.error && (
        <div className="px-6 pt-4">
          <LoadError what="general settings" error={list.error} need="read" />
          {!list.data && (
            <div className="text-faint font-mono text-[11px] mt-1">
              the fields below show built-in defaults, not the saved values
            </div>
          )}
        </div>
      )}

      <Section
        eyebrow="Display"
        actions={
          <Btn
            tone="accent"
            size="md"
            disabled={dirty.size === 0 || save.isPending || invalidRetention.length > 0}
            onClick={() => void submit()}
            data-testid="settings-general-save"
          >
            {save.isPending ? 'saving…' : `save${dirty.size > 0 ? ` (${dirty.size})` : ''}`}
          </Btn>
        }
      >
        {/* Save covers both Display and Retention fields. */}
        {save.error && (
          <div data-testid="settings-general-save-error">
            <SaveErrorBanner error={save.error} need="write" />
          </div>
        )}
        <div className="grid grid-cols-1 md:grid-cols-2 gap-3 max-w-[780px]">
          <Field label="default theme">
            <select
              value={form.default_theme}
              onChange={(e) => set('default_theme', e.target.value as Form['default_theme'])}
              className="s-input"
            >
              <option value="system">system</option>
              <option value="dark">dark</option>
              <option value="light">light</option>
            </select>
          </Field>
          <Field label="default time range">
            <select
              value={form.default_time_range}
              onChange={(e) => set('default_time_range', e.target.value as Form['default_time_range'])}
              className="s-input"
            >
              <option value="5m">5 minutes</option>
              <option value="15m">15 minutes</option>
              <option value="1h">1 hour</option>
              <option value="6h">6 hours</option>
              <option value="24h">24 hours</option>
            </select>
          </Field>
          <Field label="timezone" hint="every time on screen is shown in this zone">
            <select
              value={form.timezone}
              onChange={(e) => set('timezone', e.target.value)}
              className="s-input"
            >
              {timeZoneOptions(form.timezone).map((tz) => (
                <option key={tz} value={tz}>
                  {tz}
                </option>
              ))}
            </select>
          </Field>
          <Field label="temperature" hint="how sensor temperatures are shown">
            <select
              value={form.temperature_unit}
              onChange={(e) => set('temperature_unit', e.target.value as Form['temperature_unit'])}
              className="s-input"
              data-testid="settings-temperature-unit"
            >
              <option value="F">Fahrenheit (°F)</option>
              <option value="C">Celsius (°C)</option>
            </select>
          </Field>
          <Field
            label="new devices"
            hint={
              form.new_devices === 'approval'
                ? 'a new sender waits in Devices → Discovered until you add it · its data is stored meanwhile · devices listed when you turn this on stay listed'
                : 'every sender becomes a device as soon as it is heard from'
            }
          >
            <select
              value={form.new_devices}
              onChange={(e) => set('new_devices', e.target.value as Form['new_devices'])}
              className="s-input"
              data-testid="settings-new-devices"
            >
              <option value="auto">add automatically</option>
              <option value="approval">require approval</option>
            </select>
          </Field>
        </div>
      </Section>

      <Section
        eyebrow="Retention"
        hint="saving sets each table's TTL at once · older data is removed in the background"
      >
        {retention.error && (
          <div className="mb-3">
            <LoadError what="live retention" error={retention.error} need="read" />
          </div>
        )}
        <div className="grid grid-cols-1 gap-5 max-w-[780px]">
          {RETENTION_KEYS.map((key) => (
            <RetentionField
              key={key}
              setting={key}
              value={form[key]}
              onChange={(v) => set(key, v)}
              state={retention.data}
            />
          ))}
        </div>
      </Section>
    </div>
  )
}

const RETENTION_HINT: Record<RetentionSettingKey, string> = {
  flow_retention_days: 'how long flow rows are kept',
  counter_retention_days: 'interface counter samples and their per-minute rollup',
  log_retention_days: 'device syslog',
}

// RetentionField is one retention input with what its tables hold now:
// the TTL in force, "applying…" while ClickHouse removes the data past
// a new TTL, the size on disk and the size the entered days would come
// to (an estimate).
function RetentionField({
  setting,
  value,
  onChange,
  state,
}: {
  setting: RetentionSettingKey
  value: number
  onChange: (v: number) => void
  state: RetentionState | undefined
}) {
  const live: RetentionSettingState | undefined = state?.settings.find((s) => s.setting === setting)
  const valid = validRetentionDays(value, state?.min_days, state?.max_days)
  const bytes = live?.tables.reduce((n, t) => n + t.bytes_on_disk, 0) ?? 0
  // Each table projected on its own (they can hold different spans),
  // then summed; null when none can be.
  const projections = valid && state
    ? (live?.tables ?? []).map((t) => projectedBytes(t.bytes_on_disk, t.oldest, state.server_time, value))
    : []
  const projected = projections.some((p) => p !== null)
    ? projections.reduce<number>((n, p) => n + (p ?? 0), 0)
    : null
  const warning = setting === 'flow_retention_days' && valid ? flowRetentionWarning(value) : null
  return (
    <div className="grid grid-cols-1 md:grid-cols-[220px_1fr] gap-x-5 gap-y-2" data-testid={`retention-${setting}`}>
      <Field label={`${RETENTION_LABEL[setting]} (days)`} hint={RETENTION_HINT[setting]}>
        <input
          type="number"
          min={state?.min_days ?? 1}
          max={state?.max_days ?? 3650}
          step={1}
          value={Number.isNaN(value) ? '' : value}
          onChange={(e) => onChange(e.target.value === '' ? Number.NaN : Number(e.target.value))}
          className="s-input"
          data-testid={`retention-input-${setting}`}
        />
        {!valid && (
          <span className="block text-[11px] text-crit mt-1" data-testid={`retention-invalid-${setting}`}>
            a whole number of days from {state?.min_days ?? 1} to {state?.max_days ?? 3650}
          </span>
        )}
        {warning && (
          <span className="block text-[11px] text-warn mt-1 leading-[1.4]" data-testid="retention-flow-warning">
            {warning}
          </span>
        )}
      </Field>
      <div className="text-[12px] font-mono text-dim leading-[1.6] pt-4">
        {!live && <span className="text-faint">live state unavailable</span>}
        {live?.tables.map((t) => {
          const held = state ? daysHeld(t.oldest, state.server_time) : null
          const mismatch = !t.ttl_known || t.ttl_days !== live.days
          return (
            <div key={t.table} data-testid={`retention-table-${t.table}`}>
              <span className="text-text">{t.table}</span>
              {' · '}
              <span data-testid={`retention-ttl-${t.table}`}>
                {t.ttl_known ? `TTL ${t.ttl_days}d` : 'TTL not set by FlowScope'}
              </span>
              {' · '}
              {fmt.bytes(t.bytes_on_disk)}
              {held !== null && <span className="text-faint">{` · ${held.toFixed(1)}d held`}</span>}
              {t.applying && (
                <>
                  {' '}
                  <span data-testid={`retention-applying-${t.table}`}>
                    <Tag tone="accent" title="ClickHouse is removing the data past the new TTL">
                      applying…
                    </Tag>
                  </span>
                </>
              )}
              {mismatch && (
                <span className="block text-crit" data-testid={`retention-mismatch-${t.table}`}>
                  {t.ttl_known
                    ? `TTL is ${t.ttl_days}d, the setting is ${live.days}d: not applied · save again to retry`
                    : `the setting (${live.days}d) is not applied · save again to retry`}
                </span>
              )}
              {t.applying_fail_reason && (
                <span className="block text-crit">rewrite failing, ClickHouse retries: {t.applying_fail_reason}</span>
              )}
            </div>
          )
        })}
        {live && valid && (
          <div className="text-faint" data-testid={`retention-projection-${setting}`}>
            {projected === null
              ? 'too little data yet to estimate the size'
              : `at ${value}d ≈ ${fmt.bytes(projected)} (estimate from the days held; now ${fmt.bytes(bytes)})`}
          </div>
        )}
      </div>
    </div>
  )
}
