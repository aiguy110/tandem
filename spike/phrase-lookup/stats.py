import json,sys,glob,os,collections
for f in sorted(glob.glob(sys.argv[1]+'/*.jsonl')):
    r=[json.loads(l) for l in open(f)]
    if not r: print(os.path.basename(f),'EMPTY'); continue
    ok=sorted(x['ms'] for x in r if x['ok']); q=lambda p: ok[min(len(ok)-1,int(p*len(ok)))] if ok else '-'
    bad=collections.Counter(str(x.get('status',''))+' '+x.get('error','?')[:60] for x in r if not x['ok'])
    st=sorted(int(x['stored']) for x in r if x.get('stored'))
    print(f"{os.path.basename(f)[:-6]:22} {len(ok)}/{len(r)} p50={q(.5)} p95={q(.95)} max={ok[-1] if ok else '-'}", f"stored min/med={st[0]}/{st[len(st)//2]}" if st else '', dict(bad) or '')
