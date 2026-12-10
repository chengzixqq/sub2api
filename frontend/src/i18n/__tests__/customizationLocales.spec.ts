import { describe, expect, it } from 'vitest'

import { customizationProviders, requestMutationFields } from '@/components/admin/customization/requestMutation'
import en from '../locales/en'
import zh from '../locales/zh'

const locales = { en, zh }

describe('model customization locale copy', () => {
  it('names the page without tying it to one vendor', () => {
    expect(zh.nav.customization).toBe('魔改设置')
    expect(zh.admin.customization.title).toBe('魔改设置')
    expect(en.nav.customization).toBe('Model Customization')
    expect(en.admin.customization.title).toBe('Model Customization')
    for (const copy of [zh.admin.customization, en.admin.customization]) {
      for (const vendor of ['Claude', 'OpenAI', 'Gemini']) expect(copy.headerDescription).toContain(vendor)
    }
  })

  it('keeps the account section recognisable as the Claude part of the same settings', () => {
    expect(zh.admin.customization.accountTitle).toContain('魔改设置')
    expect(zh.admin.customization.accountTitle).toContain('Claude')
    expect(en.admin.customization.accountTitle.toLowerCase()).toContain('model customization')
    expect(en.admin.customization.accountTitle).toContain('Claude')
  })

  it.each(Object.entries(locales))('labels every vendor tab in %s', (_, messages) => {
    const copy = messages.admin.customization
    expect(copy.providerTabs).toBeTruthy()
    expect(copy.unsaved).toBeTruthy()
    for (const { key } of customizationProviders) expect(copy.providers[key]).toBeTruthy()
  })

  it.each(Object.entries(locales))('explains off, on and the 0.2.26 behavior of every opt-in switch in %s', (_, messages) => {
    const copy = messages.admin.customization
    expect(copy.mutation.description).toContain('0.2.26')
    expect(copy.mutation.noteLabels.legacy).toContain('0.2.26')
    for (const field of requestMutationFields) {
      const text = copy.fields[field.key] as Record<string, string>
      expect(text.label, field.key).toBeTruthy()
      // Exactly the notes the card renders: nothing missing, nothing left unshown.
      expect(Object.keys(text).sort(), field.key).toEqual(['label', ...field.notes].sort())
      for (const note of field.notes) {
        expect(text[note], `${field.key}.${note}`).toBeTruthy()
        expect(copy.mutation.noteLabels[note], note).toBeTruthy()
      }
    }
  })

  it('points dependent switches at the older setting that still gates them', () => {
    const zhFields = zh.admin.customization.fields
    const enFields = en.admin.customization.fields
    expect(zhFields.thinking_budget_retry_enabled.requires).toContain(zh.admin.settings.rectifier.thinkingBudget)
    expect(enFields.thinking_budget_retry_enabled.requires).toContain(en.admin.settings.rectifier.thinkingBudget)
    for (const key of ['gemini_signature_cleanup_enabled', 'gemini_signature_retry_enabled'] as const) {
      expect(zhFields[key].requires).toContain(zh.admin.settings.rectifier.thinkingSignature)
      expect(enFields[key].requires).toContain(en.admin.settings.rectifier.thinkingSignature)
      expect(zhFields[key].requires).toContain(zh.admin.settings.rectifier.title)
      expect(enFields[key].requires).toContain(en.admin.settings.rectifier.title)
    }
    expect(zhFields.gemini_identity_patch_enabled.requires).toContain('enable_identity_patch')
    expect(enFields.gemini_identity_patch_enabled.requires).toContain('enable_identity_patch')
  })

  it('identifies the switches as global settings independent of presets', () => {
    expect(zh.admin.customization.mutation.description).toContain('全局配置')
    expect(en.admin.customization.mutation.description).toContain('global switches')
    expect(zh.admin.customization.mutation.description).toContain('独立于 Claude 配置预设')
    expect(en.admin.customization.mutation.description).toContain('independently of Claude presets')
  })

  it('describes the 0.2.26 identity patch per endpoint', () => {
    const zhLegacy = zh.admin.customization.fields.gemini_identity_patch_enabled.legacy
    const enLegacy = en.admin.customization.fields.gemini_identity_patch_enabled.legacy
    expect(zhLegacy).toContain('Gemini 原生入口和 Chat Completions、Responses 入口始终注入')
    expect(zhLegacy).toContain('Messages 入口在首次转发时同样强制注入')
    expect(zhLegacy).toContain('只有签名错误后的重试请求遵从该设置')
    expect(zhLegacy).not.toContain('所有 Antigravity 请求')
    expect(enLegacy).toContain('The native Gemini, Chat Completions and Responses endpoints always injected the prompt')
    expect(enLegacy).toContain('The Messages endpoint also forced it on the first attempt')
    expect(enLegacy).toContain('only on the retry after a signature error')
    expect(enLegacy).not.toContain('every Antigravity request')
  })

  it('states that the identity switch covers every Antigravity model and endpoint', () => {
    const zhField = zh.admin.customization.fields.gemini_identity_patch_enabled
    const enField = en.admin.customization.fields.gemini_identity_patch_enabled
    for (const scope of ['Claude 与 Gemini 模型', 'Messages', 'Chat Completions', 'Responses', 'Gemini 原生入口']) {
      expect(zhField.off).toContain(scope)
    }
    for (const scope of ['Claude and Gemini models', 'Messages', 'Chat Completions', 'Responses', 'native Gemini']) {
      expect(enField.off).toContain(scope)
    }
    expect(zhField.on).toContain('覆盖全部 Antigravity 模型和入口')
    expect(enField.on).toContain('Applies to all Antigravity models and endpoints')
    expect(zhField.on).not.toContain('适用于 Gemini 原生请求和 Claude 转 Antigravity 的请求')
    expect(enField.on).not.toContain('This applies to native Gemini requests')
  })

  it('explains that tool downgrade also runs when the first cleanup changes nothing', () => {
    const zhHint = zh.admin.customization.fields.thinking_tool_downgrade_retry_enabled.hint
    const enHint = en.admin.customization.fields.thinking_tool_downgrade_retry_enabled.hint
    expect(zhHint).toContain('第一阶段没有可清理内容时直接降级')
    expect(zhHint).toContain('0.2.26')
    expect(enHint).toContain('straight away when that cleanup finds nothing to change')
    expect(enHint).toContain('0.2.26')
  })

  it('lists the same always-on repairs for each vendor in both locales', () => {
    for (const { key } of customizationProviders) {
      const zhRepairs = zh.admin.customization.mutation.repairs[key]
      const enRepairs = en.admin.customization.mutation.repairs[key]
      expect(zhRepairs.length, key).toBeGreaterThan(0)
      expect(enRepairs).toHaveLength(zhRepairs.length)
    }
  })
})
