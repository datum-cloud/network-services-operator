import { IPV4_COPY } from '../lib/ipv4-quota';
import { screen } from '@testing-library/react';

type Queries = Pick<typeof screen, 'getByRole'>;

export const dualStackRadio = (root: Queries = screen) =>
  root.getByRole('radio', { name: IPV4_COPY.dualStackLabel });

export const ipv6OnlyRadio = (root: Queries = screen) =>
  root.getByRole('radio', { name: IPV4_COPY.ipv6OnlyLabel });
