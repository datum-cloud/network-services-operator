import {
  IPV4_COPY,
  type Ipv4Availability,
  ipv4LocationsWarning,
  ipv4UnavailableMessage,
} from '../lib/ipv4-quota';
import { Button } from '@datum-cloud/datum-ui/button';
import { useField } from '@datum-cloud/datum-ui/form';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { RadioGroup, RadioGroupItem } from '@datum-cloud/datum-ui/radio-group';
import { InfoIcon, TriangleAlertIcon } from 'lucide-react';
import { type ReactNode, useEffect, useId, useRef } from 'react';

const IPV6_ONLY = 'ipv6';
const DUAL_STACK = 'dual';

export function isChecked(value: unknown): boolean {
  return value === true || value === 'on' || value === 'true';
}

export function IpFamilyField({
  availability,
  onRequest,
  locations,
  hasIpv4 = false,
  locked = false,
  resetKey = 0,
}: {
  availability: Ipv4Availability;
  onRequest: () => void;
  locations?: number;
  hasIpv4?: boolean;
  locked?: boolean;
  resetKey?: number;
}) {
  const id = useId();
  const { control } = useField('ipv4');
  const checked = isChecked(control.value);
  const enabled = !locked && (hasIpv4 || availability.canChoose);

  useEffect(() => {
    if (!locked && !enabled && checked) control.change(false);
  }, [locked, enabled, checked, control]);

  const appliedReset = useRef(resetKey);
  useEffect(() => {
    if (appliedReset.current === resetKey) return;
    appliedReset.current = resetKey;
    control.change(hasIpv4);
  }, [resetKey, hasIpv4, control]);

  const unavailable = locked ? undefined : enabled ? undefined : ipv4UnavailableMessage(availability);
  const short =
    checked &&
    !hasIpv4 &&
    availability.available !== undefined &&
    locations !== undefined &&
    locations > availability.available;

  const note = locked ? (
    <CardNote icon={InfoIcon}>{IPV4_COPY.sharedAddress}</CardNote>
  ) : unavailable ? (
    <CardNote icon={InfoIcon} onRequest={onRequest}>
      {unavailable}
    </CardNote>
  ) : short ? (
    <CardNote icon={TriangleAlertIcon} tone="warning" onRequest={onRequest}>
      {ipv4LocationsWarning(locations, availability.available ?? 0)}
    </CardNote>
  ) : undefined;

  return (
    <div className="flex flex-col gap-2">
      <p id={`${id}-label`} className="text-sm font-medium">
        {IPV4_COPY.sectionLabel}
      </p>
      <RadioGroup
        aria-labelledby={`${id}-label`}
        value={checked ? DUAL_STACK : IPV6_ONLY}
        onValueChange={(next) => control.change(next === DUAL_STACK)}
        className="grid grid-cols-1 items-stretch gap-3 sm:grid-cols-2">
        <FamilyCard id={`${id}-ipv6`} value={IPV6_ONLY} title={IPV4_COPY.ipv6OnlyLabel} disabled={locked}>
          {IPV4_COPY.ipv6OnlyDescription}
        </FamilyCard>
        <FamilyCard
          id={`${id}-dual`}
          value={DUAL_STACK}
          title={IPV4_COPY.dualStackLabel}
          disabled={!enabled}>
          {IPV4_COPY.dualStackDescription}
        </FamilyCard>
      </RadioGroup>
      {note}
    </div>
  );
}

function FamilyCard({
  id,
  value,
  title,
  disabled = false,
  children,
}: {
  id: string;
  value: string;
  title: string;
  disabled?: boolean;
  children: ReactNode;
}) {
  return (
    <div
      data-disabled={disabled || undefined}
      className="has-data-[state=checked]:border-primary has-data-[state=checked]:bg-primary/3 flex flex-col rounded-lg border transition-colors">
      <label
        htmlFor={id}
        className={`flex flex-1 items-start gap-2.5 p-3 ${disabled ? 'cursor-not-allowed opacity-60' : 'hover:bg-muted/40 cursor-pointer'}`}>
        <RadioGroupItem
          id={id}
          value={value}
          disabled={disabled}
          aria-labelledby={`${id}-title`}
          aria-describedby={`${id}-description`}
          className="mt-0.5 shrink-0"
        />
        <span className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span id={`${id}-title`} className="text-sm font-medium">
            {title}
          </span>
          <span id={`${id}-description`} className="text-muted-foreground text-xs">
            {children}
          </span>
        </span>
      </label>
    </div>
  );
}

function CardNote({
  icon,
  tone = 'muted',
  onRequest,
  children,
}: {
  icon: typeof InfoIcon;
  tone?: 'muted' | 'warning';
  onRequest?: () => void;
  children: ReactNode;
}) {
  const color =
    tone === 'warning'
      ? 'border-amber-200 bg-amber-50 text-amber-800 dark:border-amber-900 dark:bg-amber-950/40 dark:text-amber-300'
      : 'bg-muted/50 text-muted-foreground';
  return (
    <div className={`flex items-center gap-3 rounded-lg border px-3 py-2.5 text-xs ${color}`}>
      <Icon icon={icon} size={14} className="shrink-0" />
      <span className="min-w-0 flex-1">{children}</span>
      {onRequest && (
        <Button type="secondary" theme="outline" size="xs" htmlType="button" className="shrink-0" onClick={onRequest}>
          {IPV4_COPY.requestAction}
        </Button>
      )}
    </div>
  );
}

export function Ipv4Note({
  lines,
  onRequest,
  tone = 'muted',
}: {
  lines: string[];
  onRequest: () => void;
  tone?: 'muted' | 'warning' | 'danger';
}) {
  const color =
    tone === 'warning'
      ? 'text-amber-700 dark:text-amber-400'
      : tone === 'danger'
        ? 'text-destructive'
        : 'text-muted-foreground';
  return (
    <div className={`flex flex-col items-start gap-1 text-xs ${color}`}>
      {lines.map((line) => (
        <p key={line}>{line}</p>
      ))}
      <Button type="primary" theme="link" size="link" htmlType="button" onClick={onRequest}>
        {IPV4_COPY.requestAction}
      </Button>
    </div>
  );
}
