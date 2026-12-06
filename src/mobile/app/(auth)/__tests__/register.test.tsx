import { fireEvent, render, screen, waitFor } from '@testing-library/react-native';

import RegisterScreen from '../register';

// Characterization of the register screen before any restructuring (refactor plan, step C9).
// It pins what the user sees and what leaves the screen: the validation messages, the phone
// normalization, the route params handed to the OTP screen, the password strength meter.

const mockPush = jest.fn();
const mockBack = jest.fn();
jest.mock('expo-router', () => ({
  useRouter: () => ({ push: mockPush, back: mockBack, replace: jest.fn() }),
}));

const NAME = 'Nguyen Van A';
const PHONE = '912345678';
const STRONG = 'Passw0rd!';

function fill({ name = NAME, phone = PHONE, password = STRONG, agree = true } = {}) {
  fireEvent.changeText(screen.getByPlaceholderText('Enter your full name'), name);
  fireEvent.changeText(screen.getByPlaceholderText('912345678'), phone);
  fireEvent.changeText(screen.getByPlaceholderText(/at least 8 characters/), password);
  if (agree) fireEvent.press(screen.getByRole('checkbox'));
}
const next = () => screen.getByText('Next');

describe('Register screen', () => {
  beforeEach(() => {
    mockPush.mockReset();
    mockBack.mockReset();
  });

  it('shows the title and starts with nothing filled and the terms unticked', () => {
    render(<RegisterScreen />);
    expect(screen.getByText('Create account')).toBeTruthy();
    expect(screen.getByRole('checkbox').props.accessibilityState).toEqual({ checked: false });
    // no strength meter before typing (an empty password would otherwise be labelled "Empty")
    for (const l of ['Empty', 'Weak', 'Fair', 'Good', 'Strong']) expect(screen.queryByText(l)).toBeNull();
  });

  it('an empty form shows every message and goes nowhere', async () => {
    render(<RegisterScreen />);
    fireEvent.press(next());
    await waitFor(() => expect(screen.getByText('Full name must be at least 2 characters')).toBeTruthy());
    expect(screen.getByText('Invalid phone number (e.g. 867587497)')).toBeTruthy();
    expect(screen.getByText('Password must be at least 8 characters')).toBeTruthy();
    expect(screen.getByText('You must accept the terms of use')).toBeTruthy();
    expect(mockPush).not.toHaveBeenCalled();
  });

  it('refuses a phone that is not a Vietnamese mobile number', async () => {
    render(<RegisterScreen />);
    fill({ phone: '212345678' }); // first digit 2 is not 3/5/7/8/9
    fireEvent.press(next());
    await waitFor(() => expect(screen.getByText('Invalid phone number (e.g. 867587497)')).toBeTruthy());
    expect(mockPush).not.toHaveBeenCalled();
  });

  it('refuses the terms left unticked even when everything else is valid', async () => {
    render(<RegisterScreen />);
    fill({ agree: false });
    fireEvent.press(next());
    await waitFor(() => expect(screen.getByText('You must accept the terms of use')).toBeTruthy());
    expect(mockPush).not.toHaveBeenCalled();
  });

  it('ticking the terms toggles the checkbox state and the tick mark', () => {
    render(<RegisterScreen />);
    fireEvent.press(screen.getByRole('checkbox'));
    expect(screen.getByRole('checkbox').props.accessibilityState).toEqual({ checked: true });
    expect(screen.getByText('✓')).toBeTruthy();
    fireEvent.press(screen.getByRole('checkbox'));
    expect(screen.getByRole('checkbox').props.accessibilityState).toEqual({ checked: false });
    expect(screen.queryByText('✓')).toBeNull();
  });

  it('a valid form goes to the OTP screen in register mode, with the phone written with a leading 0', async () => {
    render(<RegisterScreen />);
    fill();
    fireEvent.press(next());
    await waitFor(() => expect(mockPush).toHaveBeenCalledTimes(1));
    expect(mockPush).toHaveBeenCalledWith({
      pathname: '/(auth)/otp',
      params: { phone: '0912345678', password: STRONG, fullName: NAME, mode: 'register' },
    });
  });

  it('a phone already typed with its leading 0 is passed on unchanged', async () => {
    render(<RegisterScreen />);
    fill({ phone: '0912345678' });
    fireEvent.press(next());
    await waitFor(() => expect(mockPush).toHaveBeenCalledTimes(1));
    expect(mockPush.mock.calls[0][0].params.phone).toBe('0912345678');
  });

  it('the password strength meter grades the password as it is typed', () => {
    render(<RegisterScreen />);
    const pw = screen.getByPlaceholderText(/at least 8 characters/);
    const label = (password: string) => {
      fireEvent.changeText(pw, password);
      return ['Weak', 'Fair', 'Good', 'Strong'].find((l) => screen.queryByText(l) !== null);
    };
    expect(label('abc')).toBe('Weak'); // none of the four rules
    expect(label('abcdefgh')).toBe('Weak'); // length only
    expect(label('Abcdefgh')).toBe('Fair'); // length + mixed case
    expect(label('Abcdefg1')).toBe('Good'); // length + mixed case + digit
    expect(label('Abcdef1!')).toBe('Strong'); // all four
    expect(label('Abcdef1')).toBe('Fair'); // 7 characters: the length rule is 8, so no point for it
    expect(label('')).toBeUndefined(); // typed away again: the meter disappears
  });

  it('the eye button shows and hides the password', () => {
    render(<RegisterScreen />);
    const pw = () => screen.getByPlaceholderText(/at least 8 characters/);
    expect(pw().props.secureTextEntry).toBe(true);
    fireEvent.press(screen.getByLabelText('Toggle password visibility'));
    expect(pw().props.secureTextEntry).toBe(false);
    fireEvent.press(screen.getByLabelText('Toggle password visibility'));
    expect(pw().props.secureTextEntry).toBe(true);
  });

  it('the back arrow goes back and the login link goes to login', () => {
    render(<RegisterScreen />);
    fireEvent.press(screen.getByLabelText('Back'));
    expect(mockBack).toHaveBeenCalledTimes(1);
    fireEvent.press(screen.getByText(/Already have an account/));
    expect(mockPush).toHaveBeenCalledWith('/(auth)/login');
  });
});
