<template>
  <div
    class="relative flex min-h-screen items-center justify-center overflow-hidden p-4"
    :class="{ 'veyra-appearance veyra-sky veyra-login': veyraAppearance }"
  >
    <div v-if="veyraAppearance" class="veyra-login-actions">
      <a href="/" class="veyra-control">{{ t('common.back') }}</a>
      <button type="button" class="veyra-control" @click="toggleTheme">
        {{ t(theme === 'dark' ? 'nav.lightMode' : 'nav.darkMode') }}
      </button>
    </div>
    <!-- Background -->
    <div
      v-if="!veyraAppearance"
      class="absolute inset-0 bg-gradient-to-br from-gray-50 via-primary-50/30 to-gray-100 dark:from-dark-950 dark:via-dark-900 dark:to-dark-950"
    ></div>

    <!-- Decorative Elements -->
    <div v-if="!veyraAppearance" class="pointer-events-none absolute inset-0 overflow-hidden">
      <!-- Gradient Orbs -->
      <div
        class="absolute -right-40 -top-40 h-80 w-80 rounded-full bg-primary-400/20 blur-3xl"
      ></div>
      <div
        class="absolute -bottom-40 -left-40 h-80 w-80 rounded-full bg-primary-500/15 blur-3xl"
      ></div>
      <div
        class="absolute left-1/2 top-1/2 h-96 w-96 -translate-x-1/2 -translate-y-1/2 rounded-full bg-primary-300/10 blur-3xl"
      ></div>

      <!-- Grid Pattern -->
      <div
        class="absolute inset-0 bg-[linear-gradient(rgba(20,184,166,0.03)_1px,transparent_1px),linear-gradient(90deg,rgba(20,184,166,0.03)_1px,transparent_1px)] bg-[size:64px_64px]"
      ></div>
    </div>

    <!-- Content Container -->
    <div class="relative z-10 w-full max-w-md">
      <!-- Logo/Brand -->
      <div class="auth-brand mb-8 text-center">
        <!-- Custom Logo or Default Logo -->
        <template v-if="settingsLoaded">
          <div
            class="auth-brand-logo mb-4 inline-flex h-16 w-16 items-center justify-center overflow-hidden rounded-2xl shadow-lg shadow-primary-500/30"
          >
            <img :src="siteLogo || '/logo.svg'" alt="Logo" class="h-full w-full object-contain" />
          </div>
          <h1 class="auth-brand-name mb-2 text-3xl font-bold" :class="{ 'text-gradient': !veyraAppearance }">
            {{ siteName }}
          </h1>
          <p class="auth-muted text-sm text-gray-500 dark:text-dark-400">
            {{ siteSubtitle }}
          </p>
        </template>
      </div>

      <!-- Card Container -->
      <div class="auth-card card-glass rounded-2xl p-8 shadow-glass">
        <slot />
      </div>

      <!-- Footer Links -->
      <div class="auth-muted mt-6 text-center text-sm">
        <slot name="footer" />
      </div>

      <!-- Copyright -->
      <div class="auth-muted auth-copyright mt-8 text-center text-xs text-gray-400 dark:text-dark-500">
        &copy; {{ currentYear }} {{ siteName }}. All rights reserved.
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted } from 'vue'
import { useColorMode, useStorage } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import '@/veyra-appearance.css'
import { useAppStore } from '@/stores'
import { sanitizeUrl } from '@/utils/url'

const props = defineProps<{ veyraAppearance?: boolean }>()
const { t } = useI18n()
const theme = props.veyraAppearance
  ? useColorMode({
      storageRef: useStorage<'auto' | 'light' | 'dark'>('theme', 'auto', undefined, { writeDefaults: false }),
      modes: { light: '' },
      disableTransition: false,
    })
  : null

function toggleTheme() {
  if (theme) theme.value = theme.value === 'dark' ? 'light' : 'dark'
}

const appStore = useAppStore()

const siteName = computed(() => appStore.siteName || 'Sub2API')
const siteLogo = computed(() => sanitizeUrl(appStore.siteLogo || '', { allowRelative: true, allowDataUrl: true }))
const siteSubtitle = computed(() => appStore.cachedPublicSettings?.site_subtitle || 'Subscription to API Conversion Platform')
const settingsLoaded = computed(() => appStore.publicSettingsLoaded)

const currentYear = computed(() => new Date().getFullYear())

onMounted(() => {
  appStore.fetchPublicSettings()
})
</script>

<style scoped>
.text-gradient {
  @apply bg-gradient-to-r from-primary-600 to-primary-500 bg-clip-text text-transparent;
}

.veyra-login {
  padding: 86px clamp(18px, 4vw, 32px) 32px;
}

.veyra-login-actions {
  position: absolute;
  z-index: 20;
  top: calc(16px + env(safe-area-inset-top));
  left: clamp(18px, 4vw, 44px);
  right: clamp(18px, 4vw, 44px);
  display: flex;
  justify-content: space-between;
  gap: 10px;
}

.veyra-login .auth-brand { margin-bottom: 21px; }

.veyra-login .auth-brand-logo {
  width: 52px;
  height: 52px;
  margin-bottom: 11px;
  background: var(--veyra-glass);
  box-shadow: var(--veyra-shadow);
}

.veyra-login .auth-brand-name {
  margin-bottom: 6px;
  color: var(--veyra-ink);
  font-size: clamp(1.45rem, 5vw, 1.9rem);
  line-height: 1.2;
  letter-spacing: -.035em;
  overflow-wrap: anywhere;
}

.veyra-login .auth-card {
  padding: clamp(20px, 5.4vw, 32px);
  border: 1px solid var(--veyra-rim);
  border-radius: 22px;
  background: var(--veyra-glass);
  box-shadow: var(--veyra-shadow);
  -webkit-backdrop-filter: blur(16px);
  backdrop-filter: blur(16px);
}

.veyra-login .auth-muted { color: var(--veyra-muted); }
.veyra-login .auth-copyright { margin-top: 22px; }

@media (prefers-reduced-transparency: reduce) {
  .veyra-login .auth-card { -webkit-backdrop-filter: none; backdrop-filter: none; }
}
</style>
