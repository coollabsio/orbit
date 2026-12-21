// https://docs.expo.dev/guides/using-eslint/
const { defineConfig } = require('eslint/config');
const expoConfig = require('eslint-config-expo/flat');

module.exports = defineConfig([
  expoConfig,
  {
    ignores: ['dist/*'],
  },
  {
    files: ['src/**/*.{ts,tsx}'],
    ignores: ['src/ui/Modal.tsx'],
    rules: {
      'no-restricted-imports': ['error', {
        paths: [{
          name: 'react-native',
          importNames: ['Modal'],
          message: "Import Modal from src/ui/Modal: React Native's opens in portrait only on iOS, and the unfolded iPhone Duo runs in landscape.",
        }],
      }],
    },
  },
]);
