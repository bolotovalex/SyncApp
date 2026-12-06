FROM mcr.microsoft.com/dotnet/sdk:10.0-alpine AS build
WORKDIR /src
COPY Probe.csproj Program.cs ./
RUN dotnet publish Probe.csproj --configuration Release \
    --output /out -p:UseAppHost=false -p:TreatWarningsAsErrors=true

FROM scratch
COPY --from=build /out/ /
