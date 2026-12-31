import socket
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM);s.bind(("10.0.0.1",53))
while True:
    q,a=s.recvfrom(1500);i=12
    n=[]
    while q[i]: n.append(q[i+1:i+1+q[i]].decode().lower());i+=q[i]+1
    t=int.from_bytes(q[i+1:i+3],"big");qd=q[12:i+5];ok=n==["relay","test"]
    ans=b"\xc0\x0c\0\1\0\1\0\0\0\x3c\0\4\x0a\0\0\1" if ok and t==1 else b""
    s.sendto(q[:2]+(b"\x85\x80" if ok else b"\x85\x83")+b"\0\1"+(b"\0\1" if ans else b"\0\0")+b"\0\0\0\0"+qd+ans,a)
