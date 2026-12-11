import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { api, type AlertRuleAvailable, type AlertRuleSetting } from '../../../api'
import { SectionHeader } from '../Shell'
import { Btn, Field, LoadError, SaveErrorBanner, Section, StyleScope, Tag } from '../shared'

// AlertsTuning: per-rule overrides for the Go-coded rules in
// internal/alerteng. The "available" list comes from the api so a
// new rule shipped on the backend appears here without a UI change.

export function AlertsTuning() {
  const data = useQuery({
    queryKey: ['alert-rules'],
    queryFn: () => api.listAlertRules(),
  })

  const settingsByID = new Map<string, AlertRuleSetting>()
  for (const r of data.data?.rows ?? []) settingsByID.set(r.rule_id, r)

  return (
    <div>
      <SectionHeader
        eyebrow="Alert rules"
        title="Tune the built-in detectors"
        subtitle={
          <>
            FlowScope ships rules as Go code in <code className="font-mono text-text">internal/alerteng</code>.
            Operators can enable/disable, override severity, point at a runbook, and
            tune per-rule parameters here. New rule definitions arrive in releases —
            this list is built from the api so a fresh detector appears without a
            UI change.
          </>
        }
      />
      <StyleScope />

      {data.isLoading && (
        <div className="px-6 pt-4 text-dim text-[12px] font-mono">loading…</div>
      )}

      {/* A failed load used to render nothing under the header. Rule
          forms from an earlier good load stay mounted so unsaved
          edits survive a failed refetch. */}
      {data.error && (
        <div className="px-6 pt-4">
          <LoadError what="alert rules" error={data.error} need="read" />
        </div>
      )}

      {data.data?.available.map((rule) => (
        <RuleSection
          key={rule.rule_id}
          rule={rule}
          current={settingsByID.get(rule.rule_id)}
        />
      ))}
    </div>
  )
}

function RuleSection({
  rule,
  current,
}: {
  rule: AlertRuleAvailable
  current?: AlertRuleSetting
}) {
  const qc = useQueryClient()
  const [setting, setSetting] = useState<AlertRuleSetting>(() => ({
    rule_id: rule.rule_id,
    enabled: current?.enabled ?? true,
    severity: current?.severity ?? '',
    params: { ...(current?.params ?? defaultParams(rule)) },
    runbook: current?.runbook ?? '',
    channels: current?.channels ?? [],
  }))
  // True while the operator has unsaved edits. A refetch of
  // ['alert-rules'] produces a new `current` object; only hydrate
  // from it when the form is clean so in-progress edits survive.
  const [dirty, setDirty] = useState(false)

  useEffect(() => {
    if (current && !dirty) {
      setSetting({
        rule_id: rule.rule_id,
        enabled: current.enabled,
        severity: current.severity ?? '',
        params: { ...(current.params ?? defaultParams(rule)) },
        runbook: current.runbook ?? '',
        channels: current.channels ?? [],
      })
    }
  }, [current])

  const save = useMutation({
    mutationFn: (s: AlertRuleSetting) => api.putAlertRule(s),
    // The api also rewrites this rule's seed instance (dual-write), so
    // the Per-device rules view must refetch too.
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['alert-rules'] })
      qc.invalidateQueries({ queryKey: ['alert-instances'] })
    },
    // Failed save: keep the local edits protected from refetches.
    onError: () => setDirty(true),
  })
  const submit = () => {
    // Clear dirty up front so the post-save refetch hydrates the
    // saved values; edits made while the save is in flight re-mark it.
    setDirty(false)
    save.mutate(setting)
  }

  const update = (patch: Partial<AlertRuleSetting>) => {
    setSetting({ ...setting, ...patch })
    setDirty(true)
  }
  const updateParam = (name: string, val: unknown) => {
    setSetting({ ...setting, params: { ...(setting.params ?? {}), [name]: val } })
    setDirty(true)
  }

  const effectiveSeverity = setting.severity || rule.default_severity

  return (
    <Section
      eyebrow={rule.label}
      hint={rule.rule_id}
      actions={
        <Btn
          tone="accent"
          size="md"
          disabled={!dirty || save.isPending}
          onClick={submit}
        >
          {save.isPending ? 'saving…' : 'save'}
        </Btn>
      }
    >
      {save.error && <SaveErrorBanner error={save.error} need="write" />}
      <div className="text-[13px] text-dim mb-3 max-w-[80ch]">{rule.description}</div>

      <div className="grid grid-cols-1 md:grid-cols-3 gap-3 mb-3">
        <Field label="state">
          <select
            value={setting.enabled ? 'on' : 'off'}
            onChange={(e) => update({ enabled: e.target.value === 'on' })}
            className="s-input"
          >
            <option value="on">enabled</option>
            <option value="off">disabled</option>
          </select>
        </Field>
        <Field label="severity">
          <select
            value={setting.severity || ''}
            onChange={(e) => update({ severity: e.target.value })}
            className="s-input"
          >
            <option value="">use default ({rule.default_severity})</option>
            <option value="critical">critical</option>
            <option value="warning">warning</option>
            <option value="info">info</option>
          </select>
        </Field>
        <Field label="runbook URL" hint="rendered on the alert card">
          <input
            value={setting.runbook ?? ''}
            onChange={(e) => update({ runbook: e.target.value })}
            placeholder="https://wiki.internal/runbooks/exporter-silent.md"
            className="s-input"
          />
        </Field>
      </div>

      {rule.params.length > 0 && (
        <div className="grid grid-cols-1 md:grid-cols-3 gap-3">
          {rule.params.map((p) => (
            <ParamField
              key={p.name}
              spec={p}
              value={setting.params?.[p.name]}
              onChange={(v) => updateParam(p.name, v)}
            />
          ))}
        </div>
      )}

      <div className="mt-3 text-[11px] font-mono text-faint flex items-center gap-3">
        <span>effective severity:</span>
        <Tag tone={effectiveSeverity === 'critical' ? 'crit' : effectiveSeverity === 'warning' ? 'warn' : 'accent'}>
          {effectiveSeverity}
        </Tag>
        {dirty && <span className="text-warn">· unsaved changes</span>}
      </div>
    </Section>
  )
}

function ParamField({
  spec,
  value,
  onChange,
}: {
  spec: { name: string; kind: string; default: number | string | boolean; min?: number; max?: number }
  value: unknown
  onChange: (v: unknown) => void
}) {
  const v = value === undefined ? spec.default : value
  if (spec.kind === 'int' || spec.kind === 'float') {
    return (
      <Field label={spec.name} hint={`default ${spec.default}`}>
        <input
          type="number"
          min={spec.min}
          max={spec.max}
          value={String(v ?? '')}
          onChange={(e) => onChange(Number(e.target.value))}
          className="s-input"
        />
      </Field>
    )
  }
  if (spec.kind === 'bool') {
    return (
      <Field label={spec.name} hint={`default ${String(spec.default)}`}>
        <select
          value={v ? 'true' : 'false'}
          onChange={(e) => onChange(e.target.value === 'true')}
          className="s-input"
        >
          <option value="true">true</option>
          <option value="false">false</option>
        </select>
      </Field>
    )
  }
  return (
    <Field label={spec.name} hint={`default ${String(spec.default)}`}>
      <input value={String(v ?? '')} onChange={(e) => onChange(e.target.value)} className="s-input" />
    </Field>
  )
}

function defaultParams(rule: AlertRuleAvailable): Record<string, unknown> {
  const out: Record<string, unknown> = {}
  for (const p of rule.params) out[p.name] = p.default
  return out
}
