import { act, fireEvent, render, screen, waitFor } from '@testing-library/react-native';
import { Alert } from 'react-native';
import * as SecureStore from 'expo-secure-store';

import { useKycDraftStore } from '@/src/features/kyc/stores/kyc-draft';
import { useSessionStore } from '@/src/stores/session';

import CaptureSelfieScreen from '../capture-selfie';

// Characterization of the selfie screen before any restructuring (refactor plan, step C9). It pins
// what happens around the camera permission, the quality check, the upload to /v1/kyc/submit and
// its failures, with the camera, router and network replaced.

const mockReplace = jest.fn();
const mockBack = jest.fn();
jest.mock('expo-router', () => ({
  useRouter: () => ({ replace: mockReplace, back: mockBack, push: jest.fn() }),
}));
jest.mock('@/src/features/security/useSecureScreen', () => ({ useSecureScreen: jest.fn() }));

const mockRequestPermission = jest.fn();
jest.mock('expo-camera', () => {
  /* eslint-disable @typescript-eslint/no-require-imports -- jest.mock factories cannot use imports */
  const React = require('react');
  const { View } = require('react-native');
  /* eslint-enable @typescript-eslint/no-require-imports */
  return {
    Camera: { requestCameraPermissionsAsync: () => mockRequestPermission() },
    CameraView: React.forwardRef(function CameraView(props: object, _ref: unknown) {
      return <View testID="camera" {...props} />;
    }),
  };
});

const ID_CARD = 'file:///id-card-front.jpg';
const USER = { id: 'u1', phone: '0912345678', full_name: 'A', kyc_status: 'none' } as never;

const resetStore = () => (SecureStore as unknown as { __reset: () => void }).__reset();
const fetchMock = jest.fn();

async function renderScreen(permission: 'granted' | 'denied' = 'denied') {
  mockRequestPermission.mockResolvedValue({ status: permission });
  render(<CaptureSelfieScreen />);
  // generous: the first render of this screen is slow when the whole suite runs in parallel
  await waitFor(() => expect(screen.queryByText('Requesting camera permission...')).toBeNull(), { timeout: 8000 });
}

/** takes the "photo" (no camera ref in the denied-permission mock mode) so the preview shows. */
async function takePhoto() {
  await act(async () => {
    fireEvent.press(screen.getByLabelText('Shutter'));
  });
  await waitFor(() => expect(screen.getByText('Use this photo')).toBeTruthy());
}

describe('Capture selfie screen', () => {
  let alertSpy: jest.SpyInstance;
  beforeEach(async () => {
    mockReplace.mockReset();
    mockBack.mockReset();
    fetchMock.mockReset();
    (global as unknown as { fetch: unknown }).fetch = fetchMock;
    resetStore();
    await useKycDraftStore.getState().clearDraft();
    useKycDraftStore.setState({ idCardUri: ID_CARD, selfieUri: null, loading: false });
    useSessionStore.setState({ accessToken: 'tok-123', user: USER });
    alertSpy = jest.spyOn(Alert, 'alert').mockImplementation(() => undefined);
  });
  afterEach(() => alertSpy.mockRestore());

  it('shows the permission wait first, then the mock camera when permission is denied', async () => {
    mockRequestPermission.mockResolvedValue({ status: 'denied' });
    render(<CaptureSelfieScreen />);
    expect(screen.getByText('Requesting camera permission...')).toBeTruthy();
    await waitFor(() => expect(screen.getByText('[ SELFIE MOCK ]')).toBeTruthy());
    expect(screen.queryByTestId('camera')).toBeNull();
    expect(screen.getByText('Take a selfie')).toBeTruthy();
  });

  it('shows the real camera when permission is granted', async () => {
    await renderScreen('granted');
    expect(screen.getByTestId('camera')).toBeTruthy();
    expect(screen.queryByText('[ SELFIE MOCK ]')).toBeNull();
  });

  it('the back arrow goes back', async () => {
    await renderScreen();
    fireEvent.press(screen.getByLabelText('Back'));
    expect(mockBack).toHaveBeenCalledTimes(1);
  });

  it('a blurry photo shows the blur message on the frame and stays on the camera', async () => {
    await renderScreen();
    await act(async () => {
      fireEvent.press(screen.getByText(/Test blur/));
    });
    await waitFor(() => expect(screen.getByText(/The photo is blurry/)).toBeTruthy());
    expect(screen.queryByText('Use this photo')).toBeNull();
  });

  it('a dark photo shows the light message and a good photo afterwards clears it', async () => {
    await renderScreen();
    await act(async () => {
      fireEvent.press(screen.getByText(/Test dark/));
    });
    await waitFor(() => expect(screen.getByText(/too dark or backlit/)).toBeTruthy());
    await takePhoto();
    expect(screen.queryByText(/too dark or backlit/)).toBeNull();
  });

  it('a good photo shows the preview with Retake and Use this photo; Retake returns to the camera', async () => {
    await renderScreen();
    await takePhoto();
    expect(screen.getByText('Retake')).toBeTruthy();
    expect(screen.getByText(/Make sure your face fits in the oval/)).toBeTruthy();
    fireEvent.press(screen.getByText('Retake'));
    expect(screen.getByText('[ SELFIE MOCK ]')).toBeTruthy();
  });

  it('a stored selfie draft opens straight on the preview', async () => {
    useKycDraftStore.setState({ selfieUri: 'file:///draft-selfie.jpg' });
    await renderScreen();
    expect(screen.getByText('Use this photo')).toBeTruthy();
  });

  it('Use this photo uploads both images with the bearer token, clears the draft, marks the user pending and goes to status', async () => {
    fetchMock.mockResolvedValue({ ok: true, json: async () => ({}) });
    await renderScreen();
    await takePhoto();
    await act(async () => {
      fireEvent.press(screen.getByText('Use this photo'));
    });
    await waitFor(() => expect(mockReplace).toHaveBeenCalledWith('/(kyc)/status'));

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(String(url)).toMatch(/\/v1\/kyc\/submit$/);
    expect(init.method).toBe('POST');
    expect(init.headers).toEqual({ Accept: 'application/json', Authorization: 'Bearer tok-123' });
    expect(init.body).toBeInstanceOf(FormData);

    expect(useKycDraftStore.getState().idCardUri).toBeNull();
    expect(useKycDraftStore.getState().selfieUri).toBeNull();
    expect(useSessionStore.getState().user).toMatchObject({ kyc_status: 'pending' });
    expect(useSessionStore.getState().accessToken).toBe('tok-123');
  });

  it('without the ID card photo it asks the user to go back and uploads nothing', async () => {
    useKycDraftStore.setState({ idCardUri: null });
    await renderScreen();
    await takePhoto();
    await act(async () => {
      fireEvent.press(screen.getByText('Use this photo'));
    });
    expect(fetchMock).not.toHaveBeenCalled();
    expect(alertSpy).toHaveBeenCalledWith(
      'Error',
      expect.stringContaining('front photo of your ID card'),
      [expect.objectContaining({ text: 'Back' })],
    );
    alertSpy.mock.calls[0][2][0].onPress();
    expect(mockBack).toHaveBeenCalledTimes(1);
  });

  it('an API error shows the code in an alert and does not leave the screen', async () => {
    fetchMock.mockResolvedValue({ ok: false, json: async () => ({ code: 'ERR_KYC_IMAGE_INVALID' }) });
    await renderScreen();
    await takePhoto();
    await act(async () => {
      fireEvent.press(screen.getByText('Use this photo'));
    });
    await waitFor(() => expect(alertSpy).toHaveBeenCalled());
    expect(alertSpy).toHaveBeenCalledWith('Verification error', 'Could not submit your application: ERR_KYC_IMAGE_INVALID');
    expect(mockReplace).not.toHaveBeenCalled();
    expect(useSessionStore.getState().user).toMatchObject({ kyc_status: 'none' });
  });

  it.each(['ERR_KYC_ALREADY_PENDING', 'ERR_KYC_ALREADY_VERIFIED'])(
    '%s clears the draft and goes to status without an alert',
    async (code) => {
      fetchMock.mockResolvedValue({ ok: false, json: async () => ({ code }) });
      await renderScreen();
      await takePhoto();
      await act(async () => {
        fireEvent.press(screen.getByText('Use this photo'));
      });
      await waitFor(() => expect(mockReplace).toHaveBeenCalledWith('/(kyc)/status'));
      expect(alertSpy).not.toHaveBeenCalled();
      expect(useKycDraftStore.getState().idCardUri).toBeNull();
    },
  );

  it('an error body that is not JSON still counts as an API error (ERR_UNKNOWN)', async () => {
    fetchMock.mockResolvedValue({
      ok: false,
      json: async () => {
        throw new Error('not json');
      },
    });
    await renderScreen();
    await takePhoto();
    await act(async () => {
      fireEvent.press(screen.getByText('Use this photo'));
    });
    await waitFor(() => expect(alertSpy).toHaveBeenCalled());
    expect(alertSpy).toHaveBeenCalledWith('Verification error', 'Could not submit your application: ERR_UNKNOWN');
  });

  it('an error body that is JSON but has no code is also ERR_UNKNOWN, not a network error', async () => {
    fetchMock.mockResolvedValue({ ok: false, json: async () => ({ message: 'boom' }) });
    await renderScreen();
    await takePhoto();
    await act(async () => {
      fireEvent.press(screen.getByText('Use this photo'));
    });
    await waitFor(() => expect(alertSpy).toHaveBeenCalled());
    expect(alertSpy).toHaveBeenCalledWith('Verification error', 'Could not submit your application: ERR_UNKNOWN');
    expect(screen.queryByText(/No network connection/)).toBeNull();
  });

  it('capturing again clears the previous quality error before the new check finishes', async () => {
    await renderScreen();
    await act(async () => {
      fireEvent.press(screen.getByText(/Test blur/));
    });
    await waitFor(() => expect(screen.getByText(/The photo is blurry/)).toBeTruthy());
    // the next capture is also bad but for another reason: only the new message may be on screen
    await act(async () => {
      fireEvent.press(screen.getByText(/Test dark/));
    });
    await waitFor(() => expect(screen.getByText(/too dark or backlit/)).toBeTruthy());
    expect(screen.queryByText(/The photo is blurry/)).toBeNull();
  });

  it('a dropped connection keeps the draft, shows the offline banner, and Retry uploads again', async () => {
    fetchMock.mockRejectedValueOnce(new TypeError('Network request failed'));
    await renderScreen();
    await takePhoto();
    await act(async () => {
      fireEvent.press(screen.getByText('Use this photo'));
    });
    await waitFor(() => expect(screen.getByText(/No network connection/)).toBeTruthy());
    expect(alertSpy).not.toHaveBeenCalled();
    expect(useKycDraftStore.getState().idCardUri).toBe(ID_CARD); // the draft survives
    expect(useKycDraftStore.getState().selfieUri).not.toBeNull();
    expect(mockReplace).not.toHaveBeenCalled();

    fetchMock.mockResolvedValueOnce({ ok: true, json: async () => ({}) });
    await act(async () => {
      fireEvent.press(screen.getByText('Upload again (Retry)'));
    });
    await waitFor(() => expect(mockReplace).toHaveBeenCalledWith('/(kyc)/status'));
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(useKycDraftStore.getState().idCardUri).toBeNull(); // cleared only after the success
  });

  it('without an access token the request carries no Authorization header', async () => {
    useSessionStore.setState({ accessToken: null });
    fetchMock.mockResolvedValue({ ok: true, json: async () => ({}) });
    await renderScreen();
    await takePhoto();
    await act(async () => {
      fireEvent.press(screen.getByText('Use this photo'));
    });
    await waitFor(() => expect(fetchMock).toHaveBeenCalled());
    expect(fetchMock.mock.calls[0][1].headers).toEqual({ Accept: 'application/json' });
  });
});
