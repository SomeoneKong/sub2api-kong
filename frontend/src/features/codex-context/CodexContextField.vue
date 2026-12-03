<template>
  <div class="space-y-3" data-testid="codex-context">
    <div>
      <label class="input-label mb-0">{{ t('keys.codexContext.title') }}</label>
      <p class="input-hint">{{ t('keys.codexContext.description') }}</p>
    </div>

    <p v-if="state === 'loading'" class="text-sm text-gray-500 dark:text-gray-400">{{ t('keys.codexContext.loading') }}</p>
    <p v-else-if="state === 'failed'" class="text-sm text-red-500" data-testid="codex-context-failed">
      {{ t('keys.codexContext.loadFailed') }}
    </p>

    <template v-else>
      <div class="flex items-start justify-between gap-4">
        <div>
          <span class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('keys.codexContext.expand') }}</span>
          <p class="input-hint">{{ form.expand ? t('keys.codexContext.expandOn') : t('keys.codexContext.expandOff') }}</p>
        </div>
        <Toggle v-model="form.expand" data-testid="codex-context-expand" />
      </div>

      <div>
        <button
          type="button"
          class="text-sm text-primary-600 hover:underline dark:text-primary-400"
          data-testid="codex-context-models-toggle"
          @click="showModels = !showModels"
        >
          {{ showModels ? '▾' : '▸' }} {{ t('keys.codexContext.perModel') }}{{ form.rows.length ? ` (${form.rows.length})` : '' }}
        </button>
        <div v-if="showModels" class="mt-2 space-y-2">
          <p class="input-hint">{{ t('keys.codexContext.perModelHint') }}</p>
          <div v-for="(row, index) in form.rows" :key="index" class="flex items-center gap-2" data-testid="codex-context-row">
            <input v-model="row.model" type="text" class="input min-w-0 flex-1" :placeholder="t('keys.codexContext.model')" :aria-label="t('keys.codexContext.model')" />
            <input v-model="row.contextWindow" type="text" inputmode="numeric" class="input w-32" :placeholder="t('keys.codexContext.contextWindow')" :aria-label="t('keys.codexContext.contextWindow')" />
            <input v-model="row.compactLimit" type="text" inputmode="numeric" class="input w-32" :placeholder="t('keys.codexContext.compactLimit')" :aria-label="t('keys.codexContext.compactLimit')" />
            <button type="button" class="px-1 text-gray-400 hover:text-red-500" :title="t('keys.codexContext.removeRow')" :aria-label="t('keys.codexContext.removeRow')" @click="form.rows.splice(index, 1)">×</button>
          </div>
          <button type="button" class="btn btn-secondary text-sm" data-testid="codex-context-add" @click="form.rows.push({ model: '', contextWindow: null, compactLimit: null })">
            {{ t('keys.codexContext.addRow') }}
          </button>
        </div>
      </div>

      <p class="input-hint">{{ t('keys.codexContext.note') }}</p>
    </template>
  </div>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Toggle from '@/components/common/Toggle.vue'
import type { CodexContextSettings } from '@/types'
import { defaultCodexContext, findProblem, getCodexContext, toForm, toSettings, type CodexContextForm } from './codexContext'

/** keyId 为空是新建 key：从默认设置开始，不读取。弹窗每次打开都重新挂载本组件。 */
const props = defineProps<{ keyId: number | null }>()
const { t } = useI18n()

const state = ref<'loading' | 'ready' | 'failed'>(props.keyId === null ? 'ready' : 'loading')
const form = ref<CodexContextForm>(toForm(defaultCodexContext()))
const showModels = ref(false)
let loaded: CodexContextSettings = defaultCodexContext()

onMounted(async () => {
  if (props.keyId === null) return
  try {
    loaded = await getCodexContext(props.keyId)
    form.value = toForm(loaded)
    state.value = 'ready'
  } catch {
    state.value = 'failed'
  }
})

/** 填写有问题时返回说明，没问题或没读到设置时返回空串。 */
function validate(): string {
  if (state.value !== 'ready') return ''
  const problem = findProblem(form.value)
  return problem ? t(`keys.codexContext.problem.${problem.kind}`, { model: problem.model }) : ''
}

/** 要并进保存请求的字段：没读到设置或没有改动时为空，不带 codex_context 就不会改它。 */
function payload(): { codex_context?: CodexContextSettings } {
  if (state.value !== 'ready') return {}
  const next = toSettings(form.value)
  return JSON.stringify(next) === JSON.stringify(toSettings(toForm(loaded))) ? {} : { codex_context: next }
}

defineExpose({ validate, payload })
</script>
