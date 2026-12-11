// Checagem de tipos do ponto de vista de quem USA o pacote (roda no npm test).
// Pegou em 2026-11-18: NexusynTools como `interface` não era aceito em
// generateText({ tools }) — falta de assinatura de índice para o ToolSet.
import { generateText, isStepCount, type LanguageModel } from "ai";
import { Nexusyn } from "../dist/index.js";
import { nexusynTools } from "../dist/ai-sdk.js";

export async function run(model: LanguageModel): Promise<string> {
  const nx = new Nexusyn({ apiKey: "k" });
  const r = await generateText({ model, tools: nexusynTools(nx, { userId: "u" }), stopWhen: isStepCount(3), prompt: "x" });
  const ro = await generateText({ model, tools: nexusynTools(nx, { allowWrite: false }), prompt: "y" });
  return r.text + ro.text;
}
