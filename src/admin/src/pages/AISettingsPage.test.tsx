import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// Characterization of the AI settings page before any restructuring (refactor plan, step C10): the
// key list and its toggle (with the confirm step for a key a function uses), the add-key form, the
// per-function routing rows, and what the page does without the ai.manage permission.

const h = vi.hoisted(() => ({
  keys: [] as unknown[],
  settings: [] as unknown[],
  keysLoading: false,
  keysError: null as unknown,
  createKey: vi.fn(),
  updateKey: vi.fn(),
  updateSetting: vi.fn(),
  pending: { create: false, update: false, setting: false },
}));

vi.mock('@/queries', () => ({
  useAIKeys: () => ({ data: h.keys, isLoading: h.keysLoading, error: h.keysError }),
  useAISettings: () => ({ data: h.settings, isLoading: false, error: null }),
  useCreateAIKey: () => ({ mutateAsync: h.createKey, isPending: h.pending.create }),
  useUpdateAIKey: () => ({ mutateAsync: h.updateKey, isPending: h.pending.update }),
  useUpdateAISetting: () => ({ mutateAsync: h.updateSetting, isPending: h.pending.setting }),
}));

import { useAdminStore } from '@/stores/admin';
import AISettingsPage from './AISettingsPage';

const KEY_A = { id: 'k1', name: 'Claude prod', provider: 'anthropic', is_active: true };
const KEY_B = { id: 'k2', name: 'OpenAI spare', provider: 'openai', is_active: true };
const KEY_OFF = { id: 'k3', name: 'Old key', provider: 'anthropic', is_active: false };

function signIn(role: 'superadmin' | 'viewer') {
  useAdminStore.getState().setSession('t', { id: 'a1', email: 'a@x', full_name: 'A', role });
}

describe('AISettingsPage', () => {
  let alertSpy: ReturnType<typeof vi.spyOn>;
  beforeEach(() => {
    h.keys = [KEY_A, KEY_B, KEY_OFF];
    h.settings = [];
    h.keysLoading = false;
    h.keysError = null;
    h.pending = { create: false, update: false, setting: false };
    h.createKey.mockReset().mockResolvedValue(undefined);
    h.updateKey.mockReset().mockResolvedValue(undefined);
    h.updateSetting.mockReset().mockResolvedValue(undefined);
    alertSpy = vi.spyOn(window, 'alert').mockImplementation(() => undefined);
    signIn('superadmin');
  });
  afterEach(() => {
    cleanup();
    alertSpy.mockRestore();
    useAdminStore.getState().clearSession();
  });

  it('shows Loading while the keys load', () => {
    h.keysLoading = true;
    render(<AISettingsPage />);
    expect(screen.getByText('Loading...')).toBeTruthy();
    expect(screen.queryByText('AI API keys')).toBeNull();
  });

  it('lists every key with its provider, state and a masked value', () => {
    render(<AISettingsPage />);
    expect(screen.getByText('Claude prod')).toBeTruthy();
    expect(screen.getByText('OpenAI spare')).toBeTruthy();
    expect(screen.getAllByText('ACTIVE')).toHaveLength(2);
    expect(screen.getAllByText('INACTIVE')).toHaveLength(1);
    expect(screen.getAllByText('••••••••••••••••').length).toBe(3); // no api_key on the wire
  });

  it('says how many functions use a key', () => {
    h.settings = [
      { function_name: 'kyc_scoring', provider: 'anthropic', model_name: 'm', key_id: 'k1' },
      { function_name: 'fraud_advising', provider: 'anthropic', model_name: 'm', key_id: 'k1' },
    ];
    render(<AISettingsPage />);
    expect(screen.getByText('Used by 2 functions')).toBeTruthy();
  });

  it('turning an unused key off sends the update straight away, with its name', async () => {
    render(<AISettingsPage />);
    fireEvent.click(screen.getAllByText('ACTIVE')[1]); // KEY_B, not used by any function
    await waitFor(() => expect(h.updateKey).toHaveBeenCalledTimes(1));
    expect(h.updateKey).toHaveBeenCalledWith({ id: 'k2', name: 'OpenAI spare', is_active: false });
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('turning an inactive key on never asks for confirmation', async () => {
    render(<AISettingsPage />);
    fireEvent.click(screen.getByText('INACTIVE'));
    await waitFor(() => expect(h.updateKey).toHaveBeenCalledWith({ id: 'k3', name: 'Old key', is_active: true }));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('turning ON an inactive key a function still points at does not ask either', async () => {
    h.settings = [{ function_name: 'kyc_scoring', provider: 'anthropic', model_name: 'm', key_id: 'k3' }];
    render(<AISettingsPage />);
    fireEvent.click(screen.getByText('INACTIVE'));
    await waitFor(() => expect(h.updateKey).toHaveBeenCalledWith({ id: 'k3', name: 'Old key', is_active: true }));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('turning off a key a function uses asks first; Cancel sends nothing, Confirm sends the update', async () => {
    h.settings = [{ function_name: 'kyc_scoring', provider: 'anthropic', model_name: 'm', key_id: 'k1' }];
    render(<AISettingsPage />);
    fireEvent.click(screen.getAllByText('ACTIVE')[0]); // KEY_A, used by kyc_scoring
    const dialog = await screen.findByRole('dialog', { name: 'Confirm disabling API key' });
    expect(within(dialog).getByText('Claude prod')).toBeTruthy();
    expect(within(dialog).getByText('ERR_KEY_INACTIVE')).toBeTruthy();
    expect(h.updateKey).not.toHaveBeenCalled();

    fireEvent.click(within(dialog).getByText('Cancel'));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(h.updateKey).not.toHaveBeenCalled();

    fireEvent.click(screen.getAllByText('ACTIVE')[0]);
    fireEvent.click(await screen.findByText('Confirm disable'));
    await waitFor(() => expect(h.updateKey).toHaveBeenCalledWith({ id: 'k1', name: 'Claude prod', is_active: false }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('a failed toggle alerts the error message and keeps the confirm dialog open', async () => {
    h.settings = [{ function_name: 'kyc_scoring', provider: 'anthropic', model_name: 'm', key_id: 'k1' }];
    h.updateKey.mockRejectedValue(new Error('server said no'));
    render(<AISettingsPage />);
    fireEvent.click(screen.getAllByText('ACTIVE')[0]);
    fireEvent.click(await screen.findByText('Confirm disable'));
    await waitFor(() => expect(alertSpy).toHaveBeenCalledWith('Error: server said no'));
    expect(screen.getByRole('dialog')).toBeTruthy();
  });

  it('the add-key form refuses an empty name or secret with an alert and sends nothing', async () => {
    render(<AISettingsPage />);
    fireEvent.change(screen.getByPlaceholderText('E.g. Claude 3.5 Sonnet Prod Key'), { target: { value: '   ' } });
    fireEvent.click(screen.getByText('+ Save new key'));
    expect(alertSpy).toHaveBeenCalledWith('Enter a name and an API key value.');
    expect(h.createKey).not.toHaveBeenCalled();
  });

  it('a name without a secret is refused too', async () => {
    render(<AISettingsPage />);
    fireEvent.change(screen.getByPlaceholderText('E.g. Claude 3.5 Sonnet Prod Key'), { target: { value: 'Has a name' } });
    fireEvent.change(screen.getByPlaceholderText('sk-ant-... or sk-proj-...'), { target: { value: '  ' } });
    fireEvent.click(screen.getByText('+ Save new key'));
    expect(alertSpy).toHaveBeenCalledWith('Enter a name and an API key value.');
    expect(h.createKey).not.toHaveBeenCalled();
  });

  it('adding a key sends the trimmed fields with the chosen provider, then clears name and secret', async () => {
    render(<AISettingsPage />);
    const name = screen.getByPlaceholderText('E.g. Claude 3.5 Sonnet Prod Key') as HTMLInputElement;
    const secret = screen.getByPlaceholderText('sk-ant-... or sk-proj-...') as HTMLInputElement;
    fireEvent.change(name, { target: { value: '  New key  ' } });
    fireEvent.change(secret, { target: { value: ' sk-proj-123 ' } });
    fireEvent.change(screen.getAllByRole('combobox')[0], { target: { value: 'openai' } });
    fireEvent.click(screen.getByText('+ Save new key'));
    await waitFor(() => expect(h.createKey).toHaveBeenCalledTimes(1));
    expect(h.createKey).toHaveBeenCalledWith({ name: 'New key', provider: 'openai', api_key: 'sk-proj-123' });
    await waitFor(() => expect(alertSpy).toHaveBeenCalledWith('AI key added.'));
    expect(name.value).toBe('');
    expect(secret.value).toBe('');
  });

  it('a failed add keeps what was typed and alerts the error', async () => {
    h.createKey.mockRejectedValue('plain string failure');
    render(<AISettingsPage />);
    const name = screen.getByPlaceholderText('E.g. Claude 3.5 Sonnet Prod Key') as HTMLInputElement;
    fireEvent.change(name, { target: { value: 'K' } });
    fireEvent.change(screen.getByPlaceholderText('sk-ant-... or sk-proj-...'), { target: { value: 'S' } });
    fireEvent.click(screen.getByText('+ Save new key'));
    await waitFor(() => expect(alertSpy).toHaveBeenCalledWith('Error: plain string failure'));
    expect(name.value).toBe('K');
  });

  it('shows both functions, a mock routing by default, and no key picker for mock', () => {
    render(<AISettingsPage />);
    expect(screen.getByText('🪪 KYC Scoring (Vision OCR)')).toBeTruthy();
    expect(screen.getByText('🚨 Fraud Advising (LLM Advisory)')).toBeTruthy();
    expect(screen.getAllByDisplayValue('mock-v1')).toHaveLength(2);
    expect(screen.queryByText('API Key Bind')).toBeNull();
  });

  it('switching a row to a provider fills in its default model and offers only that provider\'s active keys', () => {
    render(<AISettingsPage />);
    const row = screen.getByText('🪪 KYC Scoring (Vision OCR)').closest('div')!.parentElement!;
    const provider = within(row).getAllByRole('combobox')[0];
    fireEvent.change(provider, { target: { value: 'anthropic' } });
    expect(within(row).getByDisplayValue('claude-3-5-sonnet-20241022')).toBeTruthy();
    const options = within(row).getAllByRole('option').map((o) => o.textContent);
    expect(options).toContain('Claude prod (anthropic)');
    expect(options).not.toContain('OpenAI spare (openai)'); // other provider
    expect(options).not.toContain('Old key (anthropic)'); // inactive
    fireEvent.change(provider, { target: { value: 'openai' } });
    expect(within(row).getByDisplayValue('gpt-4o-mini')).toBeTruthy();
    fireEvent.change(provider, { target: { value: 'mock' } });
    expect(within(row).getByDisplayValue('mock-v1')).toBeTruthy();
    expect(within(row).queryByText('API Key Bind')).toBeNull();
  });

  it('saving a mock routing sends no key; saving a real one sends the chosen key', async () => {
    render(<AISettingsPage />);
    const saves = screen.getAllByText('Save routing');
    fireEvent.click(saves[0]);
    await waitFor(() => expect(h.updateSetting).toHaveBeenCalledTimes(1));
    expect(h.updateSetting).toHaveBeenCalledWith({
      function_name: 'kyc_scoring', provider: 'mock', model_name: 'mock-v1', key_id: undefined,
    });
    await waitFor(() => expect(alertSpy).toHaveBeenCalledWith('Model routing updated for kyc_scoring.'));

    const row = screen.getByText('🚨 Fraud Advising (LLM Advisory)').closest('div')!.parentElement!;
    fireEvent.change(within(row).getAllByRole('combobox')[0], { target: { value: 'anthropic' } });
    fireEvent.change(within(row).getAllByRole('combobox')[1], { target: { value: 'k1' } });
    fireEvent.click(within(row).getByText('Save routing'));
    await waitFor(() => expect(h.updateSetting).toHaveBeenCalledTimes(2));
    expect(h.updateSetting).toHaveBeenLastCalledWith({
      function_name: 'fraud_advising', provider: 'anthropic', model_name: 'claude-3-5-sonnet-20241022', key_id: 'k1',
    });
  });

  it('shows a stored routing as it is', () => {
    h.settings = [{ function_name: 'fraud_advising', provider: 'openai', model_name: 'gpt-x', key_id: 'k2' }];
    render(<AISettingsPage />);
    expect(screen.getByDisplayValue('gpt-x')).toBeTruthy();
    expect((screen.getByDisplayValue('OpenAI spare (openai)') as HTMLOptionElement).value).toBe('k2');
  });

  it('a failed routing save alerts the error', async () => {
    h.updateSetting.mockRejectedValue(new Error('bad key'));
    render(<AISettingsPage />);
    fireEvent.click(screen.getAllByText('Save routing')[0]);
    await waitFor(() => expect(alertSpy).toHaveBeenCalledWith('Error: bad key'));
  });

  it('without ai.manage every control is disabled and the reason is shown', () => {
    useAdminStore.getState().clearSession();
    signIn('viewer');
    render(<AISettingsPage />);
    expect(screen.getByText(/does not have permission/)).toBeTruthy();
    expect((screen.getAllByText('ACTIVE')[0] as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByText('+ Save new key') as HTMLButtonElement).disabled).toBe(true);
    // Quirk, pinned as it is (not fixed in a refactor): the routing buttons are disabled through the
    // same flag as "a save is in flight", so without the permission they read "Saving..." although
    // nothing is being saved.
    expect(screen.queryByText('Save routing')).toBeNull();
    const routing = screen.getAllByText('Saving...') as HTMLButtonElement[];
    expect(routing).toHaveLength(2);
    routing.forEach((b) => expect(b.disabled).toBe(true));
  });

  it('with ai.manage the permission note is absent and the controls are enabled', () => {
    render(<AISettingsPage />);
    expect(screen.queryByText(/does not have permission/)).toBeNull();
    expect((screen.getByText('+ Save new key') as HTMLButtonElement).disabled).toBe(false);
  });

  it('while a key is being created the button says Saving and is disabled', () => {
    h.pending.create = true;
    render(<AISettingsPage />);
    const b = screen.getByText('Saving...') as HTMLButtonElement;
    expect(b.disabled).toBe(true);
  });

  it('while a routing is being saved every Save routing button reads Saving and is disabled', () => {
    h.pending.setting = true;
    render(<AISettingsPage />);
    const saving = screen.getAllByText('Saving...') as HTMLButtonElement[];
    expect(saving.length).toBe(2);
    saving.forEach((b) => expect(b.disabled).toBe(true));
  });

  it('shows the load error notice', () => {
    h.keysError = new Error('HTTP 500');
    render(<AISettingsPage />);
    expect(screen.getByText(/AI configuration/)).toBeTruthy();
  });
});
