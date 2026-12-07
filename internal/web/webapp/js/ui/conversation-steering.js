import { renderConversationFiles } from './conversation-attachments.js';

// A forced follow-up is a user message inside the existing turn. Keep its
// position between completed steps and preserve its DOM during streaming.
export function createConversationSteering({container,paintText,place}) {
  const rows=new Map();
  let ordered=[];
  function update(session,turn) {
    const inputs=turn.steering||[],keep=new Set(inputs.map(input=>input.request_id));
    for(const [id,row] of rows)if(!keep.has(id)){row.group.remove();rows.delete(id);}
    ordered=inputs.map(input=>{
      let row=rows.get(input.request_id);
      if(!row) {
        const group=document.createElement('div');group.style.display='contents';
        const host=document.createElement('div');host.className='agent-msg agent-msg--user';host.dataset.steering=input.request_id;
        group.appendChild(host);
        const text=document.createElement('div');text.className='agent-response-text';host.appendChild(text);
        const files=document.createElement('div');files.className='agent-message-files hidden';host.appendChild(files);
        row={group,host,text,files};rows.set(input.request_id,row);
      }
      const revision=input.accepted_at||turn.revision;
      const field=`steering:${input.request_id}:text`;
      paintText(row.host,{id:turn.id,revision,[field]:input.text,[field+'_truncated']:input.text_truncated},field,row.text);
      renderConversationFiles(row.files,session,input.attachments||[]);
      row.completion=input.previous_completion_id;
      if(input.previous_output||input.previous_output_truncated||row.completion) {
        if(!row.previous) {
          row.previous=document.createElement('div');row.previous.className='agent-msg agent-msg--assistant';
          row.answer=document.createElement('div');row.answer.className='agent-response-text';row.previous.appendChild(row.answer);
          row.group.insertBefore(row.previous,row.host);
        }
        const output=`steering:${input.request_id}:previous_output`;
        paintText(row.previous,{id:turn.id,revision,[output]:input.previous_output,[output+'_truncated']:input.previous_output_truncated},output,row.answer);
      }
      row.after=Math.min((turn.steps||[]).length,Math.max(0,Number(input.after_step)||0));
      row.at=input.accepted_at;row.key='steering:'+input.request_id;
      return row;
    });
  }
  return {
    update,
    itemsAfter(step){return ordered.filter(row=>row.after===step).map(row=>({node:row.group,at:row.at,key:row.key}));},
    placeAfter(step,previous) {
      for(const row of ordered)if(row.after===step)previous=place(container,row.group,previous);
      return previous;
    },
    reasoningTargets(){return new Map(ordered.filter(row=>row.completion&&row.previous).map(row=>[row.completion,{group:row.group,host:row.previous}]));},
    dispose(){for(const row of rows.values())row.group.remove();rows.clear();ordered=[];},
  };
}
