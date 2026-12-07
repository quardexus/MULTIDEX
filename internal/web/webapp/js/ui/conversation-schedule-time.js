import { createScheduleCalendar } from './conversation-schedule-calendar.js';

// Calendar inputs use the viewer's local time; the API stores an exact UTC
// instant. Existing cron/interval schedules remain byte-for-byte unchanged
// when only the task or its model is edited.
const scheduleUnits = {minutes: 60, hours: 3600, days: 86400, weeks: 604800};

export function scheduleLocalDate(value) {
  const date = new Date(value);
  if (!Number.isFinite(date.getTime())) return '';
  const pad = number => String(number).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth()+1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

export function scheduleInterval(value) {
  const match = /^@every\s+(\d+(?:\.\d+)?)(h|m|s)$/.exec(String(value || '').trim());
  if (!match) return null;
  const seconds = Number(match[1]) * {h:3600,m:60,s:1}[match[2]];
  for (const unit of ['weeks','days','hours','minutes']) {
    const count = seconds / scheduleUnits[unit];
    if (count > 0 && Number.isSafeInteger(count)) return {count,unit};
  }
  return null;
}

export function scheduleDescription(job, t) {
  if (!job.schedule) return t('agent.schedule_once', 'Once');
  const interval = scheduleInterval(job.schedule);
  const timezone = job.kind === 'module_cron' ? `${t('agent.schedule_host_time','Host time')} (${job.timezone || 'Local'})` : job.timezone || 'UTC';
  return interval ? `${t('agent.schedule_every', 'Every')} ${interval.count} ${t('agent.schedule_'+interval.unit, interval.unit)}` : `${job.schedule} · ${timezone}`;
}

export function createScheduleTime({parent, t}) {
  const node = (tag, cls, host) => {const el=document.createElement(tag);el.className=cls;host?.appendChild(el);return el;};
  const text=(el,value)=>{if(el.textContent!==value)el.textContent=value;};
  const root = node('div', 'agent-schedule-timing', parent);
  const calendar = node('div', 'agent-schedule-calendar', root);
  const dateLabel=node('label','',calendar), dateText=node('span','',dateLabel), date=node('input','',dateLabel);
  date.type='datetime-local';date.step='1';date.id='agentSchedule_start_at';date.name='start_at';
  dateLabel.htmlFor=date.id;
  const picker=createScheduleCalendar({input:date,t});
  const timezone=node('small','muted',calendar);
  const repeatLabel=node('label','agent-schedule-repeat',calendar), repeat=node('input','',repeatLabel), repeatText=node('span','',repeatLabel);
  repeat.type='checkbox';repeat.id='agentSchedule_repeat';
  const intervalRow=node('div','agent-schedule-interval',calendar);
  const countLabel=node('label','',intervalRow),countText=node('span','',countLabel),count=node('input','',countLabel);
  count.type='number';count.min='1';count.step='1';count.id='agentSchedule_interval';
  const unitLabel=node('label','',intervalRow),unitText=node('span','',unitLabel),unit=node('select','',unitLabel);
  unit.id='agentSchedule_unit';
  const unitOptions=Object.keys(scheduleUnits).map(value=>{const option=node('option','',unit);option.value=value;return option;});
  const rawLabel=node('label','hidden',root),rawText=node('span','',rawLabel),raw=node('input','',rawLabel);
  raw.type='text';raw.maxLength=128;raw.placeholder='0 9 * * *';raw.id='agentSchedule_schedule';raw.name='schedule';
  const mode=node('button','agent-schedule-mode',root);mode.type='button';mode.id='agentScheduleMode';
  let advanced=false,disabled=false,baseline='',original=null;
  const values=()=>JSON.stringify([advanced,date.value,!!repeat.checked,count.value,unit.value,raw.value]);
  function render() {
    calendar.classList.toggle('hidden',advanced);rawLabel.classList.toggle('hidden',!advanced);
    intervalRow.classList.toggle('hidden',!repeat.checked);
    date.disabled=repeat.disabled=disabled||advanced;date.required=!advanced;
    count.disabled=unit.disabled=disabled||advanced||!repeat.checked;count.required=!advanced&&!!repeat.checked;
    raw.disabled=disabled||!advanced;raw.required=advanced;mode.disabled=disabled;
    text(dateText,t('agent.schedule_start_at','Date and time'));
    text(timezone,`${t('agent.schedule_timezone','Time zone')}: ${Intl.DateTimeFormat().resolvedOptions().timeZone}`);
    text(repeatText,t('agent.schedule_repeat','Repeat'));
    text(countText,t('agent.schedule_every','Every'));text(unitText,t('agent.schedule_unit','Unit'));
    for(const option of unitOptions)text(option,t('agent.schedule_'+option.value,option.value));
    text(rawText,t('agent.schedule_schedule'));
    text(mode,t(advanced?'agent.schedule_calendar':'agent.schedule_cron',advanced?'Calendar':'Cron…'));
    picker.sync();
  }
  repeat.addEventListener('change',render);
  mode.addEventListener('click',()=>{if(disabled)return;advanced=!advanced;render();});
  function reset(job=null) {
    picker.close();
    original=job;
    const parsed=scheduleInterval(job?.schedule);
    advanced=!!job?.schedule&&!parsed;
    date.value=scheduleLocalDate(job?.start_at||job?.next_run||Math.ceil((Date.now()+3600000)/60000)*60000);
    repeat.checked=!!parsed;count.value=String(parsed?.count||1);unit.value=parsed?.unit||'hours';
    raw.value=job?.schedule||'0 9 * * *';baseline=values();render();
  }
  reset();
  return {
    reset,refreshLabels:render,
    dispose(){picker.dispose();},
    setDisabled(value){if(disabled===!!value)return;disabled=!!value;render();},
    getPatch() {
      if(original&&values()===baseline)return {};
      if(advanced) {
        if(!raw.value.trim())throw new Error(t('agent.schedule_invalid_cron','Enter a cron schedule.'));
        return {schedule:raw.value.trim(),start_at:''};
      }
      const parsed=new Date(date.value);
      // Reject missing/invalid dates and DST gaps normalized by Date.
      if(!date.value||!Number.isFinite(parsed.getTime())||scheduleLocalDate(parsed).slice(0,16)!==date.value.slice(0,16)) {
        throw new Error(t('agent.schedule_invalid_date','Choose a valid date and time.'));
      }
      let schedule='';
      if(repeat.checked) {
        const amount=Number(count.value),seconds=amount*scheduleUnits[unit.value];
        if(!Number.isSafeInteger(amount)||amount<1||!Number.isSafeInteger(seconds)||seconds>9223372036) {
          throw new Error(t('agent.schedule_invalid_interval','Enter a positive whole repeat interval.'));
        }
        schedule=`@every ${seconds%3600===0?seconds/3600+'h':seconds/60+'m'}`;
      }
      const start = original?.start_at && date.value === scheduleLocalDate(original.start_at) ? new Date(original.start_at) : parsed;
      return {start_at:start.toISOString(),schedule};
    },
  };
}
