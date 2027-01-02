import type { E2EConfig } from 'e2e';
import { web } from '@e2e-dev/web';
import { createOpenAICompatible } from '@ai-sdk/openai-compatible';

const tinkerApiKey = process.env.TINKER_API_KEY || process.env.OPENAI_API_KEY || 'tinker-key';
const tinkerBaseUrl = process.env.TINKER_API_BASE_URL || 'https://tinker.thinkingmachines.dev/services/tinker-prod/oai/api/v1';
const tinkerModel = process.env.TINKER_MODEL || 'thinkingmachines/Inkling-2-Small';
const appUrl = new URL(process.env.APP_URL || 'http://127.0.0.1:18480');

const tinker = createOpenAICompatible({
  name: 'tinker',
  baseURL: tinkerBaseUrl,
  apiKey: tinkerApiKey,
});

export default {
  targets: [
    {
      engine: web(),
      app: {
        url: appUrl.href,
        command: {
          executable: 'go',
          args: ['run', 'github.com/aim-cli/aim/cmd/aim', 'web', '--foreground', '--port', appUrl.port || '18480', '--no-open'],
          reuseExisting: true,
          log: '.e2e/logs/app.log',
        },
      },
    },
  ],
  agents: {
    default: {
      model: tinker.chatModel(tinkerModel),
      system: 'You are an expert QA testing agent verifying the AIM Web Dashboard.',
    },
  },
} satisfies E2EConfig;
