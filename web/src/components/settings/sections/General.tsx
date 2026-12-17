import { hydrateConfig } from '../../../config'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { api } from '../../../api'
import { SectionHeader } from '../Shell'
import { Banner, Btn, Field, LoadError, SaveErrorBanner, Section, StyleScope } from '../shared'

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

const DEFAULTS: Form = {
  default_time_range: '5m',
  default_theme: 'system',
  timezone: 'UTC',
  flow_retention_days: 30,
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

  const qc = useQueryClient()
  const save = useMutation({
    // Only PUT keys the operator actually changed. Avoids rewriting
    // every key (and audit-logging it) on every save.
    mutationFn: async (changes: Partial<Form>) => {
      for (const [key, value] of Object.entries(changes)) {
        await api.putGeneralSetting(key, value)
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
    // refetch doesn't overwrite them and the operator can retry.
    onError: (_err, changes) =>
      setDirty((prev) => new Set([...prev, ...(Object.keys(changes) as (keyof Form)[])])),
  })
  const submit = () => {
    const changes: Partial<Form> = {}
    for (const k of dirty) Object.assign(changes, { [k]: form[k] })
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
            disabled={dirty.size === 0 || save.isPending}
            onClick={submit}
            data-testid="settings-general-save"
          >
            {save.isPending ? 'saving…' : `save${dirty.size > 0 ? ` (${dirty.size})` : ''}`}
          </Btn>
        }
      >
        {/* Save covers both Display and Retention fields. */}
        {save.error && <SaveErrorBanner error={save.error} need="write" />}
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
        hint="changing these requires a service restart"
      >
        <Banner tone="warn">
          The numbers below describe what new schema migrations would target. Live
          retention is set on the ClickHouse table TTL — restart the api / store
          init container after editing so the migration reapplies.
        </Banner>
        <div className="grid grid-cols-1 md:grid-cols-2 gap-3 max-w-[600px]">
          <Field label="flow retention (days)" hint="how long flow rows live">
            <input
              type="number"
              min={1}
              max={3650}
              value={form.flow_retention_days}
              onChange={(e) => set('flow_retention_days', Number(e.target.value) || 30)}
              className="s-input"
            />
          </Field>
          <Field label="counter retention (days)" hint="iface_counter_samples">
            <input
              type="number"
              min={1}
              max={3650}
              value={form.counter_retention_days}
              onChange={(e) => set('counter_retention_days', Number(e.target.value) || 30)}
              className="s-input"
            />
          </Field>
          <Field label="device log retention (days)" hint="device_logs (syslog)">
            <input
              type="number"
              min={1}
              max={3650}
              value={form.log_retention_days}
              onChange={(e) => set('log_retention_days', Number(e.target.value) || 14)}
              className="s-input"
              data-testid="settings-log-retention"
            />
          </Field>
        </div>
      </Section>
    </div>
  )
}
