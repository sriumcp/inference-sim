"""theta_yaml.py <family_XXX.pt> <sku fitted> <chip name> <sku shift> <out.yaml>: write a layered constant set from the family fit, on the H200 set's form."""
import sys,yaml,torch,math; sys.path.insert(0,'/tmp/w/x')
from family import NM,shift
f,sk,chip,ss,o=sys.argv[1:]; R=torch.load(f,weights_only=False); th=R[sk][0]+shift(ss); H=torch.load(f,weights_only=False)
y=yaml.safe_load(open('/tmp/w/simn/substrate/registry/experiments/invariance/theta/r12m_h100/coefficients/layered/h100-r12m.yaml')); import json
r11=json.load(open('/tmp/w/sim/substrate/registry/experiments/invariance/breadth/results/breadth-h200_sxm-r11a-physical-safe.json'))['forms']['waves']['theta']
y['name']=f'{chip}-family'; n=0
for c in y['coefficients']:
    (k,v),=c.items()
    if k in NM:
        old=r11[k]; unit=v['value']/math.exp(old)  # units, and for eps_mma2 the lockstep form's own ratio
        v['value']=math.exp(float(th[NM.index(k)]))*unit; n+=1
        lo,hi=v.get('plausible',[None,None])
        if lo is not None: v['plausible']=[min(lo,v['value']*.9),max(hi,v['value']*1.1)]
    if 'hardware' in v.get('scope',{}): v['scope']['hardware']=[chip]
yaml.safe_dump(y,open(o,'w'),sort_keys=False,width=1000); print(n,'of',len(y['coefficients']))
