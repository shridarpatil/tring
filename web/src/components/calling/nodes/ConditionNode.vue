<script setup lang="ts">
import { computed } from "vue";
import { GitBranch } from "lucide-vue-next";
import BaseNode from "./BaseNode.vue";
import { conditionRules, ruleText } from "../../../lib/condition";

defineOptions({ inheritAttrs: false });

const props = defineProps<{ data: Record<string, any> }>();

const rules = computed(() => conditionRules(props.data?.config));

// One exit per rule, in the order they are checked, then "Otherwise".
const outputHandles = computed(() => {
  const handles: { id: string; label: string; title?: string }[] = rules.value.map((r, i) => ({
    id: `rule:${r.id}`,
    label: String(i + 1),
    title: ruleText(r),
  }));
  handles.push({ id: "default", label: "Else", title: "Otherwise - no rule matched" });
  return handles;
});
</script>

<template>
  <BaseNode
    :notifies="!!data?.config?.webhook_id"
    :label="data?.label || 'Condition'"
    header-class="bg-indigo-600"
    :output-handles="outputHandles"
  >
    <template #icon><GitBranch :size="16" /></template>
    <p class="mono truncate" style="font-weight:700">{{ data?.config?.variable || "(no variable)" }}</p>
    <div v-if="rules.length > 0" style="display:flex;flex-direction:column;gap:0.125rem">
      <div v-for="(r, i) in rules" :key="r.id" class="flex gap-1">
        <span class="mono" style="font-weight:700">{{ i + 1 }}:</span>
        <span class="truncate">{{ ruleText(r) }}</span>
      </div>
    </div>
    <p v-else class="text-lighter">No rules</p>
  </BaseNode>
</template>
