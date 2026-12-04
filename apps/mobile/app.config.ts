// The app's Expo config. Push notifications need an EAS project: build with
// EAS_PROJECT_ID set (eas init prints it). Change the identifiers before publishing.
import type { ExpoConfig } from "expo/config";

const projectId = process.env.EAS_PROJECT_ID;

const config: ExpoConfig = {
  name: "TELETYPE",
  slug: "teletype",
  scheme: "teletype",
  version: "0.1.0",
  orientation: "portrait",
  userInterfaceStyle: "automatic",
  ios: {
    bundleIdentifier: process.env.TELETYPE_IOS_BUNDLE_ID ?? "computer.ascii.teletype",
    supportsTablet: true,
    infoPlist: {
      // Direct connections go to nodes on the local network.
      NSLocalNetworkUsageDescription: "TELETYPE connects straight to your nodes on this network when it can.",
      // The link is end-to-end encrypted itself (Noise), over plain WebSockets to the node.
      NSAppTransportSecurity: { NSAllowsLocalNetworking: true },
    },
  },
  android: {
    package: process.env.TELETYPE_ANDROID_PACKAGE ?? "computer.ascii.teletype",
  },
  plugins: [
    "expo-router",
    "expo-secure-store",
    ["expo-camera", { cameraPermission: "TELETYPE uses the camera to scan pairing codes.", recordAudioAndroid: false }],
    ["expo-notifications", { defaultChannel: "approvals" }],
    // Direct connections are ws:// to the node's peer port; the link encrypts them.
    ["expo-build-properties", { android: { usesCleartextTraffic: true } }],
  ],
  experiments: { typedRoutes: false },
  extra: projectId ? { eas: { projectId } } : {},
};

export default config;
