import { useState } from 'react';
import type { AIKey, AISetting } from '@/queries';
import { Badge } from '@/ui';

export function SettingRow({
  setting,
  availableKeys,
  onSave,
  isSaving,
}: {
  setting: AISetting;
  availableKeys: AIKey[];
  onSave: (
    funcName: 'kyc_scoring' | 'fraud_advising',
    provider: 'anthropic' | 'openai' | 'mock',
    modelName: string,
    keyId: string,
  ) => void;
  isSaving: boolean;
}) {
  const [provider, setProvider] = useState(setting.provider);
  const [modelName, setModelName] = useState(setting.model_name);
  const [keyId, setKeyId] = useState(setting.key_id || '');

  const filteredKeys = availableKeys.filter(
    (k) => provider === 'mock' || k.provider === provider,
  );

  return (
    <div className="bg-slate-50 rounded-xl p-3.5 border border-slate-200 flex flex-col gap-3">
      <div className="flex justify-between items-center">
        <b className="text-sm text-slate-900">
          {setting.function_name === 'kyc_scoring' ? '🪪 KYC Scoring (Vision OCR)' : '🚨 Fraud Advising (LLM Advisory)'}
        </b>
        <Badge tone="info">{provider}</Badge>
      </div>

      <div className="grid grid-cols-2 gap-3">
        <div>
          <label className="text-xs font-bold text-slate-500 mb-1 block">Provider</label>
          <select
            value={provider}
            onChange={(e) => {
              const p = e.target.value as 'anthropic' | 'openai' | 'mock';
              setProvider(p);
              if (p === 'anthropic') setModelName('claude-3-5-sonnet-20241022');
              else if (p === 'openai') setModelName('gpt-4o-mini');
              else setModelName('mock-v1');
            }}
            className="w-full h-9 px-3 rounded-lg border border-slate-200 text-xs bg-white focus:outline-none focus:ring-2 focus:ring-brand/30"
          >
            <option value="anthropic">Anthropic (Claude)</option>
            <option value="openai">OpenAI (ChatGPT)</option>
            <option value="mock">Offline test engine (no real AI)</option>
          </select>
        </div>

        <div>
          <label className="text-xs font-bold text-slate-500 mb-1 block">Model Name</label>
          <input
            type="text"
            value={modelName}
            onChange={(e) => setModelName(e.target.value)}
            className="w-full h-9 px-3 rounded-lg border border-slate-200 text-xs bg-white focus:outline-none focus:ring-2 focus:ring-brand/30"
          />
        </div>

        {provider !== 'mock' && (
          <div className="col-span-2">
            <label className="text-xs font-bold text-slate-500 mb-1 block">API Key Bind</label>
            <select
              value={keyId}
              onChange={(e) => setKeyId(e.target.value)}
              className="w-full h-9 px-3 rounded-lg border border-slate-200 text-xs bg-white focus:outline-none focus:ring-2 focus:ring-brand/30"
            >
              <option value="">-- Select an active key --</option>
              {filteredKeys.map((k) => (
                <option key={k.id} value={k.id}>
                  {k.name} ({k.provider})
                </option>
              ))}
            </select>
          </div>
        )}
      </div>

      <div className="flex justify-end mt-2">
        <button
          type="button"
          disabled={isSaving}
          onClick={() => onSave(setting.function_name, provider, modelName, keyId)}
          className="h-9 px-4 rounded-lg bg-brand text-white font-semibold text-xs cursor-pointer hover:bg-brand-600 transition-colors shadow-xs"
        >
          {isSaving ? 'Saving...' : 'Save routing'}
        </button>
      </div>
    </div>
  );
}
