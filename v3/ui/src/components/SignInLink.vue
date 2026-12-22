<script setup lang="ts">
// Text that says a sign-in is needed, linked to that sign-in on the Accounts page.
import { computed } from 'vue'
import { data } from '../stores/data'

const props = defineProps<{ jobId?: string; accountId?: string }>()

const account = computed(() => {
  if (props.accountId) return props.accountId
  const job = data.jobs.find((item) => item.id === props.jobId)
  if (job?.provider === 'web') return job.web?.ruleId
  if (job?.provider === 'drive') return 'google'
  return job?.provider
})
</script>

<template>
  <RouterLink
    class="signin-link"
    :to="{ name: 'accounts', query: account ? { account } : {} }"
  >
    <slot />
  </RouterLink>
</template>
