<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { errorMessage } from '../api/client'
import { api } from '../api/endpoints'
import type { FileOutcome, RunDetail } from '../api/types'
import PagerBar from '../components/PagerBar.vue'
import PathText from '../components/PathText.vue'
import SignInLink from '../components/SignInLink.vue'
import { formatBytes, formatDateTime, isActive, runStateText, runStateTone } from '../lib/format'
import type { Tone } from '../lib/format'
import { data, scheduleRefresh } from '../stores/data'
import { canWrite } from '../stores/session'

const route = useRoute()
const LIMIT = 100

const run = ref<RunDetail | null>(null)
const offset = ref(0)
const error = ref('')
const busy = ref(false)
let timer: ReturnType<typeof setInterval> | null = null

const active = computed(() => run.value !== null && isActive(run.value))

// The same warning for many files is shown once, with how many times it came.
const warnings = computed(() => {
  const counts = new Map<string, number>()
  for (const warning of run.value?.warnings ?? []) {
    counts.set(warning, (counts.get(warning) ?? 0) + 1)
  }
  return [...counts].map(([text, count]) => ({ text, count }))
})

async function load(): Promise<void> {
  try {
    run.value = await api.run(String(route.params.id), { offset: offset.value, limit: LIMIT })
    error.value = ''
  } catch (err) {
    error.value = errorMessage(err)
  }
}

function goTo(next: number): void {
  offset.value = next
  void load()
}

async function cancel(): Promise<void> {
  if (!run.value) return
  busy.value = true
  try {
    await api.cancelRun(run.value.id)
  } catch (err) {
    error.value = errorMessage(err)
  } finally {
    busy.value = false
    scheduleRefresh()
    void load()
  }
}

function outcomeText(outcome: FileOutcome): string {
  switch (outcome.state) {
    case 'downloaded':
      return 'Downloaded'
    case 'moved':
      return 'Moved'
    case 'unchanged':
      return 'Unchanged'
    case 'skipped':
      return 'Skipped'
    case 'failed':
      return 'Failed'
  }
}

function outcomeTone(outcome: FileOutcome): Tone {
  if (outcome.state === 'failed') return 'bad'
  if (outcome.state === 'downloaded' || outcome.state === 'moved') return 'ok'
  return 'muted'
}

watch(() => data.tick, () => void load())
watch(() => route.params.id, () => goTo(0))

onMounted(() => {
  void load()
  timer = setInterval(() => {
    if (active.value) void load()
  }, 2000)
})
onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
})
</script>

<template>
  <div class="page">
    <div class="page-head">
      <div>
        <h1>{{ run ? run.jobName : 'Run' }}</h1>
        <p
          v-if="run"
          :class="'tone-' + runStateTone(run.state)"
        >
          <SignInLink
            v-if="run.state === 'needs_login'"
            :job-id="run.jobId"
          >
            {{ runStateText(run.state) }}
          </SignInLink>
          <template v-else>
            {{ runStateText(run.state) }}
          </template>
        </p>
      </div>
      <div class="actions">
        <button
          v-if="run && active && canWrite"
          type="button"
          :disabled="busy"
          @click="cancel"
        >
          Cancel run
        </button>
        <RouterLink
          class="button"
          to="/history"
        >Back to history</RouterLink>
      </div>
    </div>

    <div
      v-if="error"
      class="notice bad"
      role="alert"
    >
      {{ error }}
    </div>
    <div
      v-if="!run && !error"
      class="empty"
    >
      Loading…
    </div>

    <template v-if="run">
      <div
        v-if="run.error"
        class="notice bad"
      >
        <SignInLink
          v-if="run.state === 'needs_login'"
          :job-id="run.jobId"
        >
          {{ run.error }}
        </SignInLink>
        <template v-else>
          {{ run.error }}
        </template>
      </div>
      <div
        v-if="run.issues.length > 0"
        class="notice bad"
      >
        <strong>Not downloaded, because of a problem found before the run started</strong>
        <ul>
          <li
            v-for="(issue, index) in run.issues"
            :key="index"
          >
            <span
              v-if="issue.path"
              class="mono"
            >{{ issue.path }}: </span>{{ issue.message }}
          </li>
        </ul>
      </div>
      <div
        v-if="run.state === 'cancelled'"
        class="notice"
      >
        This run was cancelled. Files that were already verified were kept.
      </div>
      <div
        v-if="run.warnings.length > 0"
        class="notice warn"
      >
        <strong>Warnings</strong>
        <ul>
          <li
            v-for="warning in warnings"
            :key="warning.text"
          >
            {{ warning.text }}
            <span
              v-if="warning.count > 1"
              class="sub"
            >({{ warning.count.toLocaleString() }} times)</span>
          </li>
        </ul>
      </div>

      <dl class="facts panel">
        <dt>Started by</dt>
        <dd>{{ run.trigger === 'schedule' ? 'Schedule' : run.trigger === 'agent' ? 'Agent' : 'By hand' }}</dd>
        <dt>Requested</dt>
        <dd>{{ formatDateTime(run.createdAt) }}</dd>
        <dt>Started</dt>
        <dd>{{ formatDateTime(run.startedAt) }}</dd>
        <dt>Finished</dt>
        <dd>{{ formatDateTime(run.finishedAt) }}</dd>
        <dt>Files</dt>
        <dd>{{ run.files.toLocaleString() }}</dd>
        <template v-if="run.moved">
          <dt>Moved</dt>
          <dd>{{ run.moved.toLocaleString() }}, already here and not downloaded again</dd>
        </template>
        <dt>Size</dt>
        <dd>{{ formatBytes(run.bytes) }}</dd>
        <template v-if="run.progress && active">
          <dt>Now</dt>
          <dd>
            {{ run.progress.phase }}<template v-if="run.progress.relativePath">
              · {{ run.progress.relativePath }}
            </template>
          </dd>
        </template>
      </dl>

      <div class="table-wrap">
        <table class="stack">
          <thead>
            <tr>
              <th>File</th><th>Result</th><th class="num">
                Size
              </th><th>Note</th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="outcome in run.outcomes.items"
              :key="outcome.relativePath"
            >
              <td class="path-cell mono">
                <PathText :path="outcome.relativePath" />
                <div
                  v-if="outcome.from"
                  class="sub"
                >
                  <PathText :path="'from ' + outcome.from" />
                </div>
                <div
                  v-if="outcome.from && outcome.message"
                  class="sub tone-warn"
                >
                  {{ outcome.message }}
                </div>
              </td>
              <td :class="'tone-' + outcomeTone(outcome)">
                {{ outcomeText(outcome) }}
              </td>
              <td class="num">
                {{ formatBytes(outcome.bytes) }}
              </td>
              <td class="wrap">
                {{ outcome.from ? '' : outcome.message ?? '' }}
              </td>
            </tr>
            <tr v-if="run.outcomes.items.length === 0">
              <td
                colspan="4"
                class="empty"
              >
                {{ active ? 'No files have finished yet.' : 'No files were recorded for this run.' }}
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <PagerBar
        :offset="run.outcomes.offset"
        :limit="run.outcomes.limit"
        :total="run.outcomes.total"
        @change="goTo"
      />
    </template>
  </div>
</template>
