import { useRef, useState } from "react";
import { KeyboardAvoidingView, Platform, ScrollView, Text, TextInput, View } from "react-native";
import { Redirect, router } from "expo-router";
import { CameraView, useCameraPermissions } from "expo-camera";
import * as Clipboard from "expo-clipboard";
import * as Device from "expo-device";
import { PAIRING_PREFIX } from "@teletype/surface";

import { errorText, useTeletype } from "../src/teletype.tsx";
import { Button, Card, ErrorText, Muted, Section, styles, useTheme } from "../src/ui.tsx";

/** Pairs the device with a network, from a QR code or a pasted code. */
export default function Pair() {
  const t = useTheme();
  const { state, pair } = useTeletype();
  const [permission, requestPermission] = useCameraPermissions();
  const [name, setName] = useState(Device.deviceName ?? Device.modelName ?? "Phone");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const scanning = useRef(false);

  if (state.phase === "ready") return <Redirect href="/" />;

  const submit = async (c: string) => {
    if (scanning.current) return;
    scanning.current = true;
    setBusy(true);
    setError(undefined);
    try {
      await pair(c.trim(), name.trim() || "Phone");
      router.replace("/");
    } catch (e) {
      setError(errorText(e));
    } finally {
      setBusy(false);
      scanning.current = false;
    }
  };

  return (
    <KeyboardAvoidingView style={styles.screen} behavior={Platform.OS === "ios" ? "padding" : undefined}>
      <ScrollView contentContainerStyle={styles.content} keyboardShouldPersistTaps="handled">
        <Text style={{ color: t.text, fontSize: 22, fontWeight: "700" }}>Pair with your network</Text>
        <Muted style={{ marginTop: 6, fontSize: 14 }}>
          On a computer running TELETYPE, run "teletype pair", or open its web UI and choose Node → Devices → Pair a device.
          Pairing with one node pairs this phone with every node in the network.
        </Muted>

        <Section title="Scan the QR code">
          {permission?.granted ? (
            <View style={{ borderRadius: 12, overflow: "hidden", aspectRatio: 1, backgroundColor: "#000" }}>
              <CameraView
                style={{ flex: 1 }}
                facing="back"
                barcodeScannerSettings={{ barcodeTypes: ["qr"] }}
                onBarcodeScanned={
                  busy
                    ? undefined
                    : ({ data }) => {
                        if (data.startsWith(PAIRING_PREFIX)) void submit(data);
                      }
                }
              />
            </View>
          ) : (
            <Card>
              <Muted style={{ marginBottom: 10 }}>
                {permission && !permission.canAskAgain
                  ? "Camera access is off for TELETYPE. Turn it on in Settings, or paste the code below."
                  : "TELETYPE uses the camera only to read the pairing code."}
              </Muted>
              {(!permission || permission.canAskAgain) && <Button title="Use the camera" onPress={() => void requestPermission()} />}
            </Card>
          )}
        </Section>

        <Section title="Or paste the code">
          <TextInput
            style={[styles.input, { color: t.text, borderColor: t.border, backgroundColor: t.card, fontSize: 13 }]}
            value={code}
            onChangeText={setCode}
            placeholder={`${PAIRING_PREFIX}…`}
            placeholderTextColor={t.muted}
            autoCapitalize="none"
            autoCorrect={false}
            multiline
          />
          <View style={{ flexDirection: "row", gap: 8, marginTop: 8 }}>
            <Button
              title="Paste"
              kind="secondary"
              onPress={async () => setCode((await Clipboard.getStringAsync()).trim())}
              style={{ flex: 1 }}
            />
            <Button title="Pair" onPress={() => void submit(code)} disabled={!code.trim()} busy={busy} style={{ flex: 1 }} />
          </View>
        </Section>

        <Section title="This device's name">
          <TextInput
            style={[styles.input, { color: t.text, borderColor: t.border, backgroundColor: t.card }]}
            value={name}
            onChangeText={setName}
            maxLength={80}
          />
          <Muted style={{ marginTop: 4 }}>How your nodes list it.</Muted>
        </Section>

        {busy && <Muted style={{ marginTop: 12 }}>Pairing…</Muted>}
        {error && <ErrorText>{error}</ErrorText>}
      </ScrollView>
    </KeyboardAvoidingView>
  );
}
