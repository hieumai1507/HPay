import { color } from '@/src/ui/tokens';

export function calculatePasswordStrength(password: string): {
  score: number;
  label: string;
  color: string;
} {
  if (!password) return { score: 0, label: 'Empty', color: color.neutral[300] };
  let score = 0;
  if (password.length >= 8) score++;
  if (/[A-Z]/.test(password) && /[a-z]/.test(password)) score++;
  if (/[0-9]/.test(password)) score++;
  if (/[^A-Za-z0-9]/.test(password)) score++;

  switch (score) {
    case 1:
      return { score, label: 'Weak', color: color.danger[600] };
    case 2:
      return { score, label: 'Fair', color: color.warning[600] };
    case 3:
      return { score, label: 'Good', color: color.brand[600] };
    case 4:
      return { score, label: 'Strong', color: color.success[600] };
    default:
      return { score: 0, label: 'Weak', color: color.danger[600] };
  }
}
