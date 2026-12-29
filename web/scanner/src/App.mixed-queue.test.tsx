import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, screen } from '@testing-library/react'
import App from './App'
import { renderWithQueue } from './test/render-queued'
import { rawGetAll } from './test/raw-db'
import { createTestPage, destroyAllPages, mintOn } from './test/page-fixture'
import type { StorageController } from './occurrence-readiness'
import { STORE } from './occurrence-store'
const runtime = vi.hoisted(() => ({ storage: null as StorageController | null }))
vi.mock('./occurrence-readiness', async (load) => ({ ...await load<typeof import('./occurrence-readiness')>(), get pageStorage() { return runtime.storage! } }))
beforeEach(() => { localStorage.setItem('scanner.device-token','token') })
afterEach(() => { cleanup(); destroyAllPages(); localStorage.clear(); vi.restoreAllMocks(); vi.unstubAllGlobals() })
it('preserves mixed Entry, Exit and refusal rows across transport failure, 401 and retry', async () => {
  const dbName = `mixed-retry-${crypto.randomUUID()}`
  const page=createTestPage({dbName});runtime.storage=page.storage;await page.ready()
  for(const direction of ['entry','exit',undefined] as const){
    const {scan}=await mintOn(page,direction?{type:'normal',direction,qrPayload:`${direction}-credential`}:{type:'refusal',qrPayload:'refusal-credential'})
    page.coordinator.latch({kind:'queue',occurrenceId:scan.occurrenceId,outcome:{family:'queue',cause:direction?'transport_failure':'local_refusal'},decidedAt:'2026-10-18T12:35:00.789Z'})
    await page.coordinator.persist(scan.occurrenceId)
  }
  const before=await rawGetAll(dbName,STORE.occurrences) as Record<string,unknown>[]
  const expected=before.map(row=>({occurrence_id:row.occurrenceId,qr_payload:row.qrPayload,occurred_at:row.occurredAt,...(row.localDecision?{local_decision:'revocation_refused'}:{event_type:row.direction})}))
  const sent:unknown[]=[];let response=0
  vi.stubGlobal('fetch',vi.fn(async(input:string,init?:RequestInit)=>{
    if(input.includes('voided-tickets'))return new Response(JSON.stringify({ticket_ids:[],next_cursor:null}))
    const rows=JSON.parse(init!.body as string).occurrences;sent.push(rows)
    response++
    if(response===1)throw new TypeError('Failed to fetch')
    if(response===2)return new Response('',{status:401})
    return new Response(JSON.stringify({results:rows.map((row:{occurrence_id:string})=>({occurrence_id:row.occurrence_id,result:'recorded'}))}))
  }))
  await renderWithQueue(<App/>, page);fireEvent.click(await screen.findByRole('button',{name:'Sync queued scans'}))
  await screen.findByText(/^Sync failed: No connection\./)
  expect(await rawGetAll(dbName,STORE.occurrences)).toStrictEqual(before)
  fireEvent.click(screen.getByRole('button',{name:'Sync queued scans'}));await screen.findByLabelText('Pairing token')
  expect(await rawGetAll(dbName,STORE.occurrences)).toStrictEqual(before)
  fireEvent.change(screen.getByLabelText('Pairing token'),{target:{value:'replacement-token'}})
  fireEvent.submit(screen.getByRole('form',{name:'Device pairing'}))
  fireEvent.click(await screen.findByRole('button',{name:'Sync queued scans'}));await screen.findByText('Synced 3 offline scan(s).')
  expect(sent).toStrictEqual([expected,expected,expected])
  expect(await rawGetAll(dbName,STORE.occurrences)).toStrictEqual(before.map(row=>({...row,state:'SYNCED',result:'recorded'})))
})
